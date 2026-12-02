package odx_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/drivers/virtual"
	"github.com/tomrford/gocan/isotp"
	"github.com/tomrford/gocan/odx"
	"github.com/tomrford/gocan/uds"
)

// buildTestPDX packages the human-readable XML files in testdata/ecu into a
// real PDX ZIP archive with an index.xml manifest, an unsupported ODX-F flash
// category, and a non-ODX auxiliary file.
func buildTestPDX(t *testing.T) string {
	t.Helper()
	pdxPath := filepath.Join(t.TempDir(), "inverter.pdx")
	out, err := os.Create(pdxPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(out)

	writeMember := func(name string, data []byte) {
		t.Helper()
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}

	writeMember("index.xml", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<CATALOG F-DTD-VERSION="ODX-2.2.0">
  <SHORT-NAME>inverter_pdx</SHORT-NAME>
</CATALOG>`))
	writeMember("flash.jar", []byte("aux-binary"))
	writeMember("bootloader.odx-f", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0">
  <FLASH ID="fl_boot"><SHORT-NAME>BootFlash</SHORT-NAME></FLASH>
</ODX>`))

	matches, err := filepath.Glob("testdata/ecu/*.odx-*")
	if err != nil || len(matches) == 0 {
		t.Fatalf("glob testdata/ecu: %v (count=%d)", err, len(matches))
	}
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		writeMember(filepath.Base(p), raw)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return pdxPath
}

// TestPDXUDSLifecycle exercises the full vertical stack: loading a PDX archive,
// resolving multi-layer inheritance and ComParams, configuring real virtual
// CAN + ISO-TP + UDS channels from the parsed CANConfig, and executing typed
// UDS exchanges (session control, DID read/write, packed bitfields, linear &
// scale-linear & texttable conversions, static/end-of-pdu arrays, variable
// strings, and multi-response routine control).
func TestPDXUDSLifecycle(t *testing.T) {
	pdxPath := buildTestPDX(t)
	doc, err := odx.ParseFile(pdxPath)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", pdxPath, err)
	}
	if doc.ShortName != "inverter_pdx" {
		t.Fatalf("ShortName = %q, want %q", doc.ShortName, "inverter_pdx")
	}
	if doc.ModelVersion != "2.2.0" {
		t.Fatalf("ModelVersion = %q, want 2.2.0", doc.ModelVersion)
	}

	hv, err := doc.Select("Inverter_HV")
	if err != nil {
		t.Fatalf("Select(Inverter_HV): %v", err)
	}
	lv, err := doc.Select("Inverter_LV")
	if err != nil {
		t.Fatalf("Select(Inverter_LV): %v", err)
	}

	// Verify ComParams and CANConfig extracted from protocol + variant override.
	if hv.CAN.PhysRequestID == nil || *hv.CAN.PhysRequestID != 0x7e0 {
		t.Fatalf("HV PhysRequestID = %v, want 0x7e0", hv.CAN.PhysRequestID)
	}
	if hv.CAN.PhysResponseID == nil || *hv.CAN.PhysResponseID != 0x7e8 {
		t.Fatalf("HV PhysResponseID = %v, want 0x7e8", hv.CAN.PhysResponseID)
	}
	if hv.CAN.FuncRequestID == nil || *hv.CAN.FuncRequestID != 0x7df {
		t.Fatalf("HV FuncRequestID = %v, want 0x7df", hv.CAN.FuncRequestID)
	}
	if hv.CAN.Baudrate == nil || *hv.CAN.Baudrate != 500000 || hv.CAN.DataBaudrate == nil || *hv.CAN.DataBaudrate != 2000000 {
		t.Fatalf("HV baudrates = %v / %v, want 500000 / 2000000", hv.CAN.Baudrate, hv.CAN.DataBaudrate)
	}
	if !hv.CAN.CANFD || hv.CAN.MaxPayloadSize == nil || *hv.CAN.MaxPayloadSize != 64 {
		t.Fatalf("HV CANFD=%v MaxPayloadSize=%v, want true / 64", hv.CAN.CANFD, hv.CAN.MaxPayloadSize)
	}
	if hv.CAN.P2Max == nil || *hv.CAN.P2Max != 50*time.Millisecond {
		t.Fatalf("HV P2Max = %v, want 50ms", hv.CAN.P2Max)
	}
	if hv.CAN.P2StarMax == nil || *hv.CAN.P2StarMax != 5*time.Second {
		t.Fatalf("HV P2StarMax = %v, want 5s", hv.CAN.P2StarMax)
	}
	if hv.CAN.S3Client == nil || *hv.CAN.S3Client != 4*time.Second {
		t.Fatalf("HV S3Client = %v, want 4s", hv.CAN.S3Client)
	}

	// Verify LV variant overrides CAN IDs and suppresses HV_Discharge.
	if lv.CAN.PhysRequestID == nil || *lv.CAN.PhysRequestID != 0x7e1 || lv.CAN.PhysResponseID == nil || *lv.CAN.PhysResponseID != 0x7e9 {
		t.Fatalf("LV CAN IDs = %v/%v, want 0x7e1/0x7e9", lv.CAN.PhysRequestID, lv.CAN.PhysResponseID)
	}
	if _, ok := hv.ServiceByName("HV_Discharge"); !ok {
		t.Fatal("Inverter_HV missing inherited HV_Discharge service")
	}
	if _, ok := lv.ServiceByName("HV_Discharge"); ok {
		t.Fatal("Inverter_LV should have excluded HV_Discharge via NOT-INHERITED-DIAG-COMMS")
	}

	// Verify state charts, preconditions, and transitions.
	if len(hv.Sessions) != 2 || len(hv.SecurityLevels) != 2 {
		t.Fatalf("states: sessions=%d security=%d, want 2/2", len(hv.Sessions), len(hv.SecurityLevels))
	}
	sessSvc, ok := hv.ServiceByName("DiagnosticSessionControl")
	if !ok || len(sessSvc.Preconditions) != 1 || len(sessSvc.Transitions) != 1 {
		t.Fatalf("DiagnosticSessionControl state metadata incomplete: ok=%v pre=%d tr=%d", ok, len(sessSvc.Preconditions), len(sessSvc.Transitions))
	}
	if sessSvc.Transitions[0].From.ShortName != "Default" || sessSvc.Transitions[0].To.ShortName != "Extended" {
		t.Fatalf("unexpected transition %s -> %s", sessSvc.Transitions[0].From.ShortName, sessSvc.Transitions[0].To.ShortName)
	}

	// Verify unsupported constructs surfaced as non-fatal diagnostics.
	var sawFlash, sawJob, sawRatFunc bool
	for _, d := range hv.Diagnostics {
		switch {
		case d.Kind == odx.DiagnosticDocument && strings.Contains(d.Message, "FLASH"):
			sawFlash = true
		case d.Kind == odx.DiagnosticService && strings.Contains(d.Message, "SINGLE-ECU-JOB"):
			sawJob = true
		case d.Kind == odx.DiagnosticMessage && strings.Contains(d.Message, "RAT-FUNC"):
			sawRatFunc = true
		}
	}
	if !sawFlash || !sawJob || !sawRatFunc {
		t.Fatalf("missing expected unsupported diagnostics: flash=%v job=%v ratfunc=%v (all=%+v)", sawFlash, sawJob, sawRatFunc, hv.Diagnostics)
	}
	ratSvc, ok := hv.ServiceByName("RatFunc_Read")
	if !ok || len(ratSvc.PositiveResponses) != 1 || !errors.Is(ratSvc.PositiveResponses[0].CodecError(), odx.ErrUnsupported) {
		t.Fatalf("RatFunc_Read should expose ErrUnsupported on its positive response")
	}

	// Verify ECU-SHARED-DATA priority: HV overrides DOP_TempScale (0.1 degC),
	// LV keeps BaseVariant's DOP_TempScale (1.0 degC).
	hvTelDID, ok := hv.DIDByIdentifier(0x1001)
	if !ok || len(hvTelDID.Read) != 1 {
		t.Fatal("HV missing DID 0x1001")
	}
	lvTelDID, ok := lv.DIDByIdentifier(0x1001)
	if !ok || len(lvTelDID.Read) != 1 {
		t.Fatal("LV missing DID 0x1001")
	}
	hvTelRec := hvTelDID.Read[0].PositiveResponses[0].Record
	lvTelRec := lvTelDID.Read[0].PositiveResponses[0].Record
	if hvTelRec.Fields[0].Unit != "degC" {
		t.Fatalf("HV Temperature unit = %q, want degC (resolved via UNIT-SNREF)", hvTelRec.Fields[0].Unit)
	}
	// Independently verify exact bytes (matching odxtools oracle for all fields,
	// with HV Temperature = 25.5 -> raw 655 = 0x028f under Shared_Types).
	wantHVTelemetryRecord, _ := hex.DecodeString("028fcdff4b9d940a4447a000cafe02")
	gotHVTelemetryRecord, err := hvTelRec.Encode(odx.Values{
		"Temperature": 25.5,
		"Current":     -12.75,
		"SoC":         37.5,
		"Mode":        5,
		"FaultCode":   19,
		"AdcRaw":      0x2a5,
		"BusVoltage":  798.5,
		"BuildTag":    []byte{0xca, 0xfe},
		"Health":      "Degraded",
	})
	if err != nil {
		t.Fatalf("HV telemetry encode: %v", err)
	}
	if !bytes.Equal(gotHVTelemetryRecord, wantHVTelemetryRecord) {
		t.Fatalf("HV telemetry bytes = %x, want %x", gotHVTelemetryRecord, wantHVTelemetryRecord)
	}
	// On LV (no Shared_Types parent), Temperature=25.0 encodes to 0x0041 (65).
	gotLVTelemetryRecord, err := lvTelRec.Encode(odx.Values{
		"Temperature": 25.0,
		"Current":     0.0,
		"SoC":         80.0, // segment 2: raw = 80 + 50 = 130 = 0x82
		"Mode":        0,
		"FaultCode":   0,
		"AdcRaw":      0,
		"BusVoltage":  0.0,
		"BuildTag":    []byte{0x00, 0x00},
		"Health":      "OK",
	})
	if err != nil {
		t.Fatalf("LV telemetry encode: %v", err)
	}
	wantLVTelemetryRecord, _ := hex.DecodeString("004100008200000000000000000000")
	if !bytes.Equal(gotLVTelemetryRecord, wantLVTelemetryRecord) {
		t.Fatalf("LV telemetry bytes = %x, want %x", gotLVTelemetryRecord, wantLVTelemetryRecord)
	}

	// --- Vertical E2E UDS session over virtual CAN + ISO-TP + UDS ---
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	capture := gocan.NewCapture()
	var net virtual.Network
	testerBus, err := net.Open(ctx, capture, virtual.Config{ID: 1, Name: "tester"})
	if err != nil {
		t.Fatal(err)
	}
	defer testerBus.Close()
	ecuBus, err := net.Open(ctx, capture, virtual.Config{ID: 2, Name: "ecu"})
	if err != nil {
		t.Fatal(err)
	}
	defer ecuBus.Close()

	// Configure ISO-TP addressing directly from the parsed ODX CANConfig!
	testerTP, err := isotp.New(testerBus, isotp.Config{
		TransmitID: *hv.CAN.PhysRequestID,
		ReceiveID:  *hv.CAN.PhysResponseID,
	})
	if err != nil {
		t.Fatal(err)
	}
	ecuTP, err := isotp.New(ecuBus, isotp.Config{
		TransmitID: *hv.CAN.PhysResponseID,
		ReceiveID:  *hv.CAN.PhysRequestID,
	})
	if err != nil {
		t.Fatal(err)
	}

	client, err := uds.New(testerTP, uds.Config{
		P2Timeout:     *hv.CAN.P2Max,
		P2StarTimeout: *hv.CAN.P2StarMax,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulated ECU server speaking raw UDS over ISO-TP.
	storedVIN := []byte("WBA1234567890ABCD")
	routineCalls := 0
	ecuErrCh := make(chan error, 1)
	go func() {
		for {
			pdu, err := ecuTP.Receive(ctx)
			if err != nil {
				ecuErrCh <- err
				return
			}
			if len(pdu) == 0 {
				continue
			}
			var resp []byte
			switch pdu[0] {
			case 0x10: // DiagnosticSessionControl
				resp = []byte{0x50, pdu[1], 0x00, 0x32, 0x01, 0xf4}
			case 0x2e: // WriteDataByIdentifier
				did := binary.BigEndian.Uint16(pdu[1:3])
				if did == 0xf190 {
					storedVIN = append([]byte(nil), pdu[3:]...)
					resp = []byte{0x6e, pdu[1], pdu[2]}
				}
			case 0x22: // ReadDataByIdentifier
				did := binary.BigEndian.Uint16(pdu[1:3])
				switch did {
				case 0xf190:
					resp = append([]byte{0x62, pdu[1], pdu[2]}, storedVIN...)
				case 0x1001:
					resp = append([]byte{0x62, 0x10, 0x01}, wantHVTelemetryRecord...)
				case 0x1002: // STATIC-FIELD (3 cells) - oracle bytes: 0e42 0e74 0e83
					cells, _ := hex.DecodeString("6210020e420e740e83")
					resp = cells
				case 0x1003: // END-OF-PDU-FIELD (2 cells) - oracle bytes: 0fa0 0faa
					dyn, _ := hex.DecodeString("6210030fa00faa")
					resp = dyn
				case 0x1004: // MIN-MAX-LENGTH-TYPE END-OF-PDU UTF-8
					resp = append([]byte{0x62, 0x10, 0x04}, []byte("Inverter-μC")...)
				case 0x1005: // MIN-MAX-LENGTH-TYPE ZERO-terminated ASCII
					resp = append([]byte{0x62, 0x10, 0x05}, []byte("REV-A\x00")...)
				}
			case 0x31: // RoutineControl SelfTest
				routineCalls++
				if routineCalls == 1 {
					// PR_SelfTestBusy (status=1, RetryAfterMs=250)
					resp = []byte{0x71, pdu[1], pdu[2], pdu[3], 0x01, 0x00, 0xfa}
				} else {
					// PR_SelfTestOK (status=0, Score=98)
					resp = []byte{0x71, pdu[1], pdu[2], pdu[3], 0x00, 0x62}
				}
			}
			if len(resp) > 0 {
				if err := ecuTP.Send(ctx, resp); err != nil {
					ecuErrCh <- err
					return
				}
			}
		}
	}()

	// Stage 1: Session control encoded/decoded as full UDS PDUs via odx.Service.
	reqPDU, err := sessSvc.Request.Encode(odx.Values{"Session": "Extended"})
	if err != nil {
		t.Fatalf("encode session request: %v", err)
	}
	if !bytes.Equal(reqPDU, []byte{0x10, 0x03}) {
		t.Fatalf("session req PDU = %x, want 1003", reqPDU)
	}
	udsResp, err := client.Do(ctx, uds.Request{Service: uds.ServiceID(reqPDU[0]), Data: reqPDU[1:]})
	if err != nil {
		t.Fatalf("UDS session control: %v", err)
	}
	rawRespPDU := append([]byte{byte(udsResp.Service) + 0x40}, udsResp.Data...)
	matchedPR, sessVals, err := sessSvc.DecodeResponseWithRequest(rawRespPDU, reqPDU)
	if err != nil {
		t.Fatalf("decode session response: %v", err)
	}
	if matchedPR.ShortName != "PR_Session" || sessVals["P2Server"] != uint64(50) || sessVals["P2StarServer"] != uint64(500) {
		t.Fatalf("session decoded = %s %+v", matchedPR.ShortName, sessVals)
	}

	// Stage 2: Write + Read VIN DID via uds.Client DID helpers + odx Record codecs.
	vinDID, ok := hv.DIDByIdentifier(0xf190)
	if !ok || len(vinDID.Read) != 1 || len(vinDID.Write) != 1 {
		t.Fatalf("VIN DID 0xf190 not properly grouped: ok=%v", ok)
	}
	newVIN := "GOCANODX220TEST01"
	vinRecBytes, err := vinDID.Write[0].Request.Record.Encode(odx.Values{"VIN": newVIN})
	if err != nil {
		t.Fatalf("encode VIN record: %v", err)
	}
	if err := client.WriteDataByIdentifier(ctx, vinDID.Identifier, vinRecBytes); err != nil {
		t.Fatalf("WriteDataByIdentifier(VIN): %v", err)
	}
	readVINBytes, err := client.ReadDataByIdentifier(ctx, vinDID.Identifier)
	if err != nil {
		t.Fatalf("ReadDataByIdentifier(VIN): %v", err)
	}
	vinVals, err := vinDID.Read[0].PositiveResponses[0].Record.Decode(readVINBytes)
	if err != nil {
		t.Fatalf("decode VIN record: %v", err)
	}
	if vinVals["VIN"] != newVIN {
		t.Fatalf("decoded VIN = %q, want %q", vinVals["VIN"], newVIN)
	}

	// Stage 3: Read Telemetry DID (multi-frame ISO-TP) and decode every field.
	telData, err := client.ReadDataByIdentifier(ctx, 0x1001)
	if err != nil {
		t.Fatalf("ReadDataByIdentifier(Telemetry): %v", err)
	}
	telVals, err := hvTelRec.Decode(telData)
	if err != nil {
		t.Fatalf("decode Telemetry: %v", err)
	}
	if math.Abs(telVals["Temperature"].(float64)-25.5) > 1e-6 {
		t.Fatalf("Temperature = %v, want 25.5", telVals["Temperature"])
	}
	if math.Abs(telVals["Current"].(float64)-(-12.75)) > 1e-6 {
		t.Fatalf("Current = %v, want -12.75", telVals["Current"])
	}
	if math.Abs(telVals["SoC"].(float64)-37.5) > 1e-6 {
		t.Fatalf("SoC = %v, want 37.5", telVals["SoC"])
	}
	if telVals["Mode"] != uint64(5) || telVals["FaultCode"] != uint64(19) || telVals["AdcRaw"] != uint64(0x2a5) {
		t.Fatalf("bitfields = Mode:%v FaultCode:%v AdcRaw:%v", telVals["Mode"], telVals["FaultCode"], telVals["AdcRaw"])
	}
	if math.Abs(telVals["BusVoltage"].(float64)-798.5) > 1e-3 {
		t.Fatalf("BusVoltage = %v, want 798.5", telVals["BusVoltage"])
	}
	if !bytes.Equal(telVals["BuildTag"].([]byte), []byte{0xca, 0xfe}) {
		t.Fatalf("BuildTag = %x, want cafe", telVals["BuildTag"])
	}
	if telVals["Health"] != "Degraded" {
		t.Fatalf("Health = %v, want Degraded", telVals["Health"])
	}

	// Stage 4: STATIC-FIELD, END-OF-PDU-FIELD, and MIN-MAX-LENGTH-TYPE DIDs.
	cellsDID, _ := hv.DIDByIdentifier(0x1002)
	cellsRaw, err := client.ReadDataByIdentifier(ctx, 0x1002)
	if err != nil {
		t.Fatalf("ReadDataByIdentifier(CellBank): %v", err)
	}
	cellsVals, err := cellsDID.Read[0].PositiveResponses[0].Record.Decode(cellsRaw)
	if err != nil {
		t.Fatalf("decode CellBank: %v", err)
	}
	wantCells := []odx.Values{{"Millivolts": uint64(3650)}, {"Millivolts": uint64(3700)}, {"Millivolts": uint64(3715)}}
	if !reflect.DeepEqual(cellsVals["Cells"], wantCells) {
		t.Fatalf("CellBank = %#v, want %#v", cellsVals["Cells"], wantCells)
	}

	dynDID, _ := hv.DIDByIdentifier(0x1003)
	dynRaw, err := client.ReadDataByIdentifier(ctx, 0x1003)
	if err != nil {
		t.Fatalf("ReadDataByIdentifier(DynamicCells): %v", err)
	}
	dynVals, err := dynDID.Read[0].PositiveResponses[0].Record.Decode(dynRaw)
	if err != nil {
		t.Fatalf("decode DynamicCells: %v", err)
	}
	wantDyn := []odx.Values{{"Millivolts": uint64(4000)}, {"Millivolts": uint64(4010)}}
	if !reflect.DeepEqual(dynVals["Cells"], wantDyn) {
		t.Fatalf("DynamicCells = %#v, want %#v", dynVals["Cells"], wantDyn)
	}

	labelDID, _ := hv.DIDByIdentifier(0x1004)
	labelRaw, err := client.ReadDataByIdentifier(ctx, 0x1004)
	if err != nil {
		t.Fatalf("ReadDataByIdentifier(Label): %v", err)
	}
	labelVals, err := labelDID.Read[0].PositiveResponses[0].Record.Decode(labelRaw)
	if err != nil {
		t.Fatalf("decode Label: %v", err)
	}
	if labelVals["Label"] != "Inverter-μC" {
		t.Fatalf("Label = %q, want Inverter-μC", labelVals["Label"])
	}

	zeroDID, _ := hv.DIDByIdentifier(0x1005)
	zeroRaw, err := client.ReadDataByIdentifier(ctx, 0x1005)
	if err != nil {
		t.Fatalf("ReadDataByIdentifier(ZeroLabel): %v", err)
	}
	zeroVals, err := zeroDID.Read[0].PositiveResponses[0].Record.Decode(zeroRaw)
	if err != nil {
		t.Fatalf("decode ZeroLabel: %v", err)
	}
	if zeroVals["ZeroLabel"] != "REV-A" {
		t.Fatalf("ZeroLabel = %q, want REV-A", zeroVals["ZeroLabel"])
	}

	// Stage 5: RoutineControl with PHYSICAL-DEFAULT-VALUE omitted and 2 POS-RESPONSEs.
	routineSvc, ok := hv.ServiceByName("SelfTest_Start")
	if !ok {
		t.Fatal("missing SelfTest_Start")
	}
	// Omit TestMask -> should encode PHYSICAL-DEFAULT-VALUE = 7.
	rReq, err := routineSvc.Request.Encode(odx.Values{})
	if err != nil {
		t.Fatalf("encode SelfTest_Start default: %v", err)
	}
	if !bytes.Equal(rReq, []byte{0x31, 0x01, 0xff, 0x01, 0x07}) {
		t.Fatalf("SelfTest_Start req = %x, want 3101ff0107", rReq)
	}
	// First call returns PR_SelfTestBusy; second returns PR_SelfTestOK.
	r1, err := client.Do(ctx, uds.Request{Service: uds.ServiceID(rReq[0]), Data: rReq[1:]})
	if err != nil {
		t.Fatalf("RoutineControl 1: %v", err)
	}
	pr1, v1, err := routineSvc.DecodeResponseWithRequest(append([]byte{byte(r1.Service) + 0x40}, r1.Data...), rReq)
	if err != nil {
		t.Fatalf("decode RoutineControl 1: %v", err)
	}
	if pr1.ShortName != "PR_SelfTestBusy" || v1["RetryAfterMs"] != uint64(250) {
		t.Fatalf("RoutineControl 1 = %s %+v", pr1.ShortName, v1)
	}

	r2, err := client.Do(ctx, uds.Request{Service: uds.ServiceID(rReq[0]), Data: rReq[1:]})
	if err != nil {
		t.Fatalf("RoutineControl 2: %v", err)
	}
	pr2, v2, err := routineSvc.DecodeResponseWithRequest(append([]byte{byte(r2.Service) + 0x40}, r2.Data...), rReq)
	if err != nil {
		t.Fatalf("decode RoutineControl 2: %v", err)
	}
	if pr2.ShortName != "PR_SelfTestOK" || v2["Score"] != uint64(98) {
		t.Fatalf("RoutineControl 2 = %s %+v", pr2.ShortName, v2)
	}

	cancel()
	<-ecuErrCh
}
