package odx_test

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tomrford/gocan/odx"
)

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

type errReaderAt struct{ err error }

func (r errReaderAt) ReadAt([]byte, int64) (int, error) { return 0, r.err }

func TestParseAndContainerFailureModes(t *testing.T) {
	t.Run("nil reader", func(t *testing.T) {
		if _, err := odx.Parse("x", nil); err == nil {
			t.Fatal("expected error for nil reader")
		}
	})

	t.Run("reader failure is not classified as invalid or unsupported", func(t *testing.T) {
		sentinel := errors.New("disk read fault")
		_, err := odx.Parse("broken.odx-d", errReader{err: sentinel})
		if !errors.Is(err, sentinel) {
			t.Fatalf("got %v, want %v", err, sentinel)
		}
		if errors.Is(err, odx.ErrInvalid) || errors.Is(err, odx.ErrUnsupported) {
			t.Fatalf("reader error should not match ErrInvalid/ErrUnsupported: %v", err)
		}
	})

	t.Run("malformed XML and non-ODX root", func(t *testing.T) {
		for _, xmlInput := range []string{
			`<ODX><DIAG-LAYER-CONTAINER>`,
			`<NOTODX/>`,
			`<ODX MODEL-VERSION="2.2.0"><A/><B/></ODX>`,
			`<ODX MODEL-VERSION="2.2.0"><UNKNOWN-CATEGORY/></ODX>`,
		} {
			_, err := odx.Parse("bad.odx", strings.NewReader(xmlInput))
			if !errors.Is(err, odx.ErrInvalid) {
				t.Fatalf("input %q: got %v, want ErrInvalid", xmlInput, err)
			}
		}
	})

	t.Run("unsupported XML charset", func(t *testing.T) {
		xmlInput := `<?xml version="1.0" encoding="Shift_JIS"?><ODX MODEL-VERSION="2.2.0"><DIAG-LAYER-CONTAINER ID="c"><SHORT-NAME>C</SHORT-NAME></DIAG-LAYER-CONTAINER></ODX>`
		_, err := odx.Parse("jis.odx", strings.NewReader(xmlInput))
		if !errors.Is(err, odx.ErrUnsupported) {
			t.Fatalf("got %v, want ErrUnsupported", err)
		}
	})

	t.Run("bad ZIP and empty PDX", func(t *testing.T) {
		bad := bytes.NewReader([]byte("not-a-zip"))
		if _, err := odx.ParsePDX("bad.pdx", bad, int64(bad.Len())); !errors.Is(err, odx.ErrInvalid) {
			t.Fatalf("bad zip: got %v, want ErrInvalid", err)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("readme.txt")
		_, _ = io.WriteString(w, "no odx here")
		_ = zw.Close()
		empty := bytes.NewReader(buf.Bytes())
		if _, err := odx.ParsePDX("empty.pdx", empty, int64(empty.Len())); !errors.Is(err, odx.ErrInvalid) {
			t.Fatalf("empty pdx: got %v, want ErrInvalid", err)
		}
		sentinel := errors.New("storage I/O fault")
		_, err := odx.ParsePDX("iofail.pdx", errReaderAt{err: sentinel}, 1024)
		if !errors.Is(err, sentinel) {
			t.Fatalf("ReaderAt error: got %v, want %v", err, sentinel)
		}
		if errors.Is(err, odx.ErrInvalid) || errors.Is(err, odx.ErrUnsupported) {
			t.Fatalf("ParsePDX I/O error should not match ErrInvalid/ErrUnsupported: %v", err)
		}
	})
}

func TestSelectionInheritanceAndODX201(t *testing.T) {
	t.Run("selection rules and concurrent Select", func(t *testing.T) {
		doc, err := odx.ParseFiles(
			"testdata/ecu/can_params.odx-cs",
			"testdata/ecu/uds_can.odx-c",
			"testdata/ecu/protocol.odx-d",
			"testdata/ecu/base.odx-d",
			"testdata/ecu/variant.odx-d",
		)
		if err != nil {
			t.Fatalf("ParseFiles: %v", err)
		}
		// Multiple ECU variants => Select("") must reject.
		if _, err := doc.Select(""); err == nil {
			t.Fatal("expected error for Select(\"\") when two ECU variants exist")
		}
		if _, err := doc.Select("NoSuchLayer"); err == nil {
			t.Fatal("expected error for unknown layer")
		}

		// Concurrent Select calls must return independent, race-free catalogs.
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				db, err := doc.Select("Inverter_HV")
				if err != nil {
					t.Errorf("concurrent Select: %v", err)
					return
				}
				if _, ok := db.DIDByIdentifier(0xf190); !ok {
					t.Error("missing DID 0xf190")
				}
			}()
		}
		wg.Wait()
	})

	t.Run("cyclic PARENT-REF detected without infinite loop", func(t *testing.T) {
		xmlInput := `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc">
    <SHORT-NAME>Cyclic</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv_a">
        <SHORT-NAME>A</SHORT-NAME>
        <PARENT-REFS><PARENT-REF xsi:type="BASE-VARIANT-REF" ID-REF="bv_b"/></PARENT-REFS>
      </BASE-VARIANT>
      <BASE-VARIANT ID="bv_b">
        <SHORT-NAME>B</SHORT-NAME>
        <PARENT-REFS><PARENT-REF xsi:type="BASE-VARIANT-REF" ID-REF="bv_a"/></PARENT-REFS>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`
		doc, err := odx.Parse("cyclic.odx-d", strings.NewReader(xmlInput))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		db, err := doc.Select("A")
		if err != nil {
			t.Fatalf("Select(A): %v", err)
		}
		foundCycle := false
		for _, d := range db.Diagnostics {
			if d.Kind == odx.DiagnosticInheritance && strings.Contains(d.Message, "cyclic") {
				foundCycle = true
			}
		}
		if !foundCycle {
			t.Fatalf("expected cyclic PARENT-REF diagnostic, got %+v", db.Diagnostics)
		}
	})

	t.Run("ODX 2.0.1 COMPARAM-SPEC direct COMPARAMS and auto-select", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		add := func(name, content string) {
			w, _ := zw.Create(name)
			_, _ = io.WriteString(w, content)
		}
		add("params.odx-c", `<?xml version="1.0" encoding="ISO-8859-1"?>
<ODX MODEL-VERSION="2.0.1" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <COMPARAM-SPEC ID="cs_201">
    <SHORT-NAME>LegacyParams</SHORT-NAME>
    <COMPARAMS>
      <COMPARAM ID="cp_req" PARAM-CLASS="ADDRESSING"><SHORT-NAME>CP_CanPhysReqId</SHORT-NAME><PHYSICAL-DEFAULT-VALUE>0x700</PHYSICAL-DEFAULT-VALUE></COMPARAM>
      <COMPARAM ID="cp_resp" PARAM-CLASS="ADDRESSING"><SHORT-NAME>CP_CanRespUSDTId</SHORT-NAME><PHYSICAL-DEFAULT-VALUE>0x708</PHYSICAL-DEFAULT-VALUE></COMPARAM>
      <COMPARAM ID="cp_p2" PARAM-CLASS="TIMING"><SHORT-NAME>CP_P2Max</SHORT-NAME><PHYSICAL-DEFAULT-VALUE>75000</PHYSICAL-DEFAULT-VALUE></COMPARAM>
    </COMPARAMS>
  </COMPARAM-SPEC>
</ODX>`)
		add("ecu.odx-d", `<?xml version="1.0" encoding="ISO-8859-1"?>
<ODX MODEL-VERSION="2.0.1" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc_201">
    <SHORT-NAME>LegacyECU</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv_only">
        <SHORT-NAME>OnlyBase</SHORT-NAME>
        <COMPARAM-REFS>
          <COMPARAM-REF ID-REF="cp_req" DOCREF="LegacyParams" DOCTYPE="COMPARAM-SPEC"/>
          <COMPARAM-REF ID-REF="cp_resp" DOCREF="LegacyParams" DOCTYPE="COMPARAM-SPEC"/>
          <COMPARAM-REF ID-REF="cp_p2" DOCREF="LegacyParams" DOCTYPE="COMPARAM-SPEC"/>
        </COMPARAM-REFS>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`)
		_ = zw.Close()

		r := bytes.NewReader(buf.Bytes())
		doc, err := odx.ParsePDX("legacy201.pdx", r, int64(r.Len()))
		if err != nil {
			t.Fatalf("ParsePDX: %v", err)
		}
		// Single BASE-VARIANT and no ECU-VARIANT => Select("") auto-selects it.
		db, err := doc.Select("")
		if err != nil {
			t.Fatalf("Select(\"\"): %v", err)
		}
		if db.Layer.ShortName != "OnlyBase" {
			t.Fatalf("auto-selected %q, want OnlyBase", db.Layer.ShortName)
		}
		if db.CAN.PhysRequestID == nil || *db.CAN.PhysRequestID != 0x700 ||
			db.CAN.PhysResponseID == nil || *db.CAN.PhysResponseID != 0x708 ||
			db.CAN.P2Max == nil || *db.CAN.P2Max != 75*time.Millisecond {
			t.Fatalf("ODX 2.0.1 CANConfig = %+v", db.CAN)
		}
	})
}

func TestLayoutAndCodecEdgeCases(t *testing.T) {
	t.Run("overlap, struct cycle, wide int, and BIT-MASK + UTF16 + FLOAT64 + PHYS-CONST", func(t *testing.T) {
		xmlInput := `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc">
    <SHORT-NAME>Edges</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv">
        <SHORT-NAME>EdgeECU</SHORT-NAME>
        <DIAG-DATA-DICTIONARY-SPEC>
          <DATA-OBJECT-PROPS>
            <DATA-OBJECT-PROP ID="dop_u8">
              <SHORT-NAME>U8</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_wide">
              <SHORT-NAME>U128</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>128</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_masked">
              <SHORT-NAME>Masked</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32">
                <BIT-LENGTH>8</BIT-LENGTH>
                <BIT-MASK>0F</BIT-MASK>
              </DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_f64_le">
              <SHORT-NAME>F64LE</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_FLOAT64" IS-HIGHLOW-BYTE-ORDER="false">
                <BIT-LENGTH>64</BIT-LENGTH>
              </DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_FLOAT64"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_utf16_le">
              <SHORT-NAME>UTF16LE</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UNICODE2STRING" IS-HIGHLOW-BYTE-ORDER="false">
                <BIT-LENGTH>32</BIT-LENGTH>
              </DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UNICODE2STRING"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_open_lin">
              <SHORT-NAME>OpenLin</SHORT-NAME>
              <COMPU-METHOD>
                <CATEGORY>LINEAR</CATEGORY>
                <COMPU-INTERNAL-TO-PHYS>
                  <COMPU-SCALES>
                    <COMPU-SCALE>
                      <LOWER-LIMIT INTERVAL-TYPE="OPEN">0</LOWER-LIMIT>
                      <UPPER-LIMIT INTERVAL-TYPE="CLOSED">10</UPPER-LIMIT>
                      <COMPU-RATIONAL-COEFFS>
                        <COMPU-NUMERATOR><V>0</V><V>2</V></COMPU-NUMERATOR>
                        <COMPU-DENOMINATOR><V>1</V></COMPU-DENOMINATOR>
                      </COMPU-RATIONAL-COEFFS>
                    </COMPU-SCALE>
                  </COMPU-SCALES>
                </COMPU-INTERNAL-TO-PHYS>
              </COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_FLOAT32"/>
            </DATA-OBJECT-PROP>
          </DATA-OBJECT-PROPS>
          <STRUCTURES>
            <STRUCTURE ID="st_cyc_a">
              <SHORT-NAME>CycA</SHORT-NAME>
              <PARAMS><PARAM xsi:type="VALUE"><SHORT-NAME>B</SHORT-NAME><DOP-REF ID-REF="st_cyc_b"/></PARAM></PARAMS>
            </STRUCTURE>
            <STRUCTURE ID="st_cyc_b">
              <SHORT-NAME>CycB</SHORT-NAME>
              <PARAMS><PARAM xsi:type="VALUE"><SHORT-NAME>A</SHORT-NAME><DOP-REF ID-REF="st_cyc_a"/></PARAM></PARAMS>
            </STRUCTURE>
          </STRUCTURES>
        </DIAG-DATA-DICTIONARY-SPEC>

        <DIAG-COMMS>
          <DIAG-SERVICE ID="s_overlap"><SHORT-NAME>Overlap</SHORT-NAME><REQUEST-REF ID-REF="rq_overlap"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_cycle"><SHORT-NAME>Cycle</SHORT-NAME><REQUEST-REF ID-REF="rq_cycle"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_wide"><SHORT-NAME>Wide</SHORT-NAME><REQUEST-REF ID-REF="rq_wide"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_rich"><SHORT-NAME>Rich</SHORT-NAME><REQUEST-REF ID-REF="rq_rich"/></DIAG-SERVICE>
        </DIAG-COMMS>

        <REQUESTS>
          <REQUEST ID="rq_overlap">
            <SHORT-NAME>RQ_Overlap</SHORT-NAME>
            <PARAMS>
              <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>A</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><BIT-POSITION>0</BIT-POSITION><DOP-REF ID-REF="dop_u8"/></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>B</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><BIT-POSITION>4</BIT-POSITION><DOP-REF ID-REF="dop_u8"/></PARAM>
            </PARAMS>
          </REQUEST>

          <REQUEST ID="rq_cycle">
            <SHORT-NAME>RQ_Cycle</SHORT-NAME>
            <PARAMS>
              <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>C</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="st_cyc_a"/></PARAM>
            </PARAMS>
          </REQUEST>

          <REQUEST ID="rq_wide">
            <SHORT-NAME>RQ_Wide</SHORT-NAME>
            <PARAMS>
              <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>Key</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_wide"/></PARAM>
            </PARAMS>
          </REQUEST>

          <REQUEST ID="rq_rich">
            <SHORT-NAME>RQ_Rich</SHORT-NAME>
            <PARAMS>
              <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
              <PARAM xsi:type="PHYS-CONST"><SHORT-NAME>ConstTag</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><PHYS-CONSTANT-VALUE>171</PHYS-CONSTANT-VALUE><DOP-REF ID-REF="dop_u8"/></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>Masked</SHORT-NAME><BYTE-POSITION>2</BYTE-POSITION><DOP-REF ID-REF="dop_masked"/></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>F64</SHORT-NAME><BYTE-POSITION>3</BYTE-POSITION><DOP-REF ID-REF="dop_f64_le"/></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>Text16</SHORT-NAME><BYTE-POSITION>11</BYTE-POSITION><DOP-REF ID-REF="dop_utf16_le"/></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>OpenLin</SHORT-NAME><BYTE-POSITION>15</BYTE-POSITION><DOP-REF ID-REF="dop_open_lin"/></PARAM>
              <PARAM xsi:type="RESERVED"><SHORT-NAME>Pad</SHORT-NAME><BYTE-POSITION>16</BYTE-POSITION><BIT-LENGTH>8</BIT-LENGTH></PARAM>
            </PARAMS>
          </REQUEST>
        </REQUESTS>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`
		doc, err := odx.Parse("edges.odx-d", strings.NewReader(xmlInput))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		db, err := doc.Select("EdgeECU")
		if err != nil {
			t.Fatalf("Select: %v", err)
		}

		// Overlap must fail codec with ErrInvalid.
		ov, _ := db.ServiceByName("Overlap")
		if !errors.Is(ov.Request.CodecError(), odx.ErrInvalid) {
			t.Fatalf("Overlap codec err = %v, want ErrInvalid", ov.Request.CodecError())
		}

		// Structure cycle must fail message with ErrInvalid.
		cy, _ := db.ServiceByName("Cycle")
		if !errors.Is(cy.Request.Err, odx.ErrInvalid) {
			t.Fatalf("Cycle message err = %v, want ErrInvalid", cy.Request.Err)
		}

		// >64-bit integer keeps metadata but reports ErrUnsupported on codec.
		wd, _ := db.ServiceByName("Wide")
		if wd.Request.Record == nil || len(wd.Request.Record.Fields) != 1 || wd.Request.Record.Fields[0].BitLength != 128 {
			t.Fatalf("Wide field metadata not preserved: %+v", wd.Request.Record)
		}
		if !errors.Is(wd.Request.Record.CodecError(), odx.ErrUnsupported) {
			t.Fatalf("Wide codec err = %v, want ErrUnsupported", wd.Request.Record.CodecError())
		}

		// Rich service: PHYS-CONST (0xAB), BIT-MASK (0x0F), FLOAT64 LE, UTF-16LE, OPEN limit, trailing RESERVED.
		rich, _ := db.ServiceByName("Rich")
		if err := rich.Request.CodecError(); err != nil {
			t.Fatalf("Rich codec err: %v", err)
		}
		pdu, err := rich.Request.Encode(odx.Values{
			"Masked":  0x5a, // masked with 0x0f => 0x0a
			"F64":     -12.5,
			"Text16":  "Hi",
			"OpenLin": 2.0, // raw = 1 (inside (0, 10])
		})
		if err != nil {
			t.Fatalf("Rich encode: %v", err)
		}
		// Expected bytes:
		// [0]=2e [1]=ab [2]=0a [3..10]=float64(-12.5) LE (00000000000029c0)
		// [11..14]="Hi" UTF-16LE (48006900) [15]=01 [16]=00 (RESERVED)
		wantPDU, _ := hex.DecodeString("2eab0a00000000000029c0480069000100")
		if !bytes.Equal(pdu, wantPDU) {
			t.Fatalf("Rich PDU = %x, want %x", pdu, wantPDU)
		}
		// Decode with high nibble set in byte 2 (0xfa) -> BIT-MASK 0x0f extracts 0x0a.
		withNoise := append([]byte(nil), pdu...)
		withNoise[2] = 0xfa
		dec, err := rich.Request.Decode(withNoise)
		if err != nil {
			t.Fatalf("Rich decode: %v", err)
		}
		if dec["Masked"] != uint64(0x0a) || math.Abs(dec["F64"].(float64)-(-12.5)) > 1e-12 || dec["Text16"] != "Hi" || dec["OpenLin"] != float64(2.0) {
			t.Fatalf("Rich decoded = %+v", dec)
		}

		// Runtime rejection checks:
		// 1. OPEN lower limit (0) must reject raw=0 on encode and decode.
		if _, err := rich.Request.Encode(odx.Values{"Masked": 1, "F64": 0.0, "Text16": "Hi", "OpenLin": 0.0}); err == nil {
			t.Fatal("expected OPEN lower limit to reject physical 0.0")
		}
		badOpen := append([]byte(nil), pdu...)
		badOpen[15] = 0x00
		if _, err := rich.Request.Decode(badOpen); err == nil {
			t.Fatal("expected OPEN lower limit to reject raw 0 on decode")
		}
		// 2. PHYS-CONST mismatch on decode.
		badConst := append([]byte(nil), pdu...)
		badConst[1] = 0xff
		if _, err := rich.Request.Decode(badConst); err == nil {
			t.Fatal("expected PHYS-CONST mismatch error on decode")
		}
		// 3. Unknown field and missing field on encode.
		if _, err := rich.Request.Encode(odx.Values{"Unknown": 1}); err == nil {
			t.Fatal("expected error for unknown field")
		}
		if _, err := rich.Request.Encode(odx.Values{"Masked": 1}); err == nil {
			t.Fatal("expected error for missing required field")
		}
	})

	t.Run("TEXTTABLE default label, MATCHING-REQUEST mismatch, and trailing bytes after ZERO terminator", func(t *testing.T) {
		doc, err := odx.ParseFiles(
			"testdata/ecu/can_params.odx-cs",
			"testdata/ecu/uds_can.odx-c",
			"testdata/ecu/protocol.odx-d",
			"testdata/ecu/base.odx-d",
			"testdata/ecu/variant.odx-d",
		)
		if err != nil {
			t.Fatalf("ParseFiles: %v", err)
		}
		hv, err := doc.Select("Inverter_HV")
		if err != nil {
			t.Fatalf("Select: %v", err)
		}

		// Health raw=99 hits COMPU-DEFAULT-VALUE "Fault".
		telDID, _ := hv.DIDByIdentifier(0x1001)
		rawTel, _ := hex.DecodeString("028fcdff4b9d940a4447a000cafe63")
		vals, err := telDID.Read[0].PositiveResponses[0].Record.Decode(rawTel)
		if err != nil {
			t.Fatalf("decode with default label: %v", err)
		}
		if vals["Health"] != "Fault" {
			t.Fatalf("Health = %v, want Fault", vals["Health"])
		}

		// MATCHING-REQUEST-PARAM mismatch on session response.
		sessSvc, _ := hv.ServiceByName("DiagnosticSessionControl")
		if _, _, err := sessSvc.DecodeResponseWithRequest([]byte{0x50, 0x02, 0x00, 0x32, 0x01, 0xf4}, []byte{0x10, 0x03}); err == nil {
			t.Fatal("expected MATCHING-REQUEST-PARAM mismatch error")
		}

		// Unexpected trailing bytes after ZERO terminator must be rejected.
		zeroDID, _ := hv.DIDByIdentifier(0x1005)
		if _, err := zeroDID.Read[0].PositiveResponses[0].Record.Decode([]byte("REV-A\x00EXTRA")); err == nil {
			t.Fatal("expected error for trailing bytes after ZERO terminator")
		}
		// Embedded ZERO delimiter in value must be rejected on encode.
		if _, err := zeroDID.Read[0].PositiveResponses[0].Record.Encode(odx.Values{"ZeroLabel": "AB\x00CD"}); err == nil {
			t.Fatal("expected error when ZERO-terminated value contains embedded NUL")
		}
	})
}

func TestSpecEdgeCaseRegressions(t *testing.T) {
	t.Run("cross-container REQUEST-REF preserves target layer scope and multi-protocol CANConfig does not mix", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		add := func(name, content string) {
			w, _ := zw.Create(name)
			_, _ = io.WriteString(w, content)
		}
		add("params.odx-cs", `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0">
  <COMPARAM-SUBSET ID="cps"><SHORT-NAME>CPs</SHORT-NAME>
    <COMPARAMS>
      <COMPARAM ID="cp_req"><SHORT-NAME>CP_CanPhysReqId</SHORT-NAME><PHYSICAL-DEFAULT-VALUE>0</PHYSICAL-DEFAULT-VALUE></COMPARAM>
      <COMPARAM ID="cp_resp"><SHORT-NAME>CP_CanRespUSDTId</SHORT-NAME><PHYSICAL-DEFAULT-VALUE>0</PHYSICAL-DEFAULT-VALUE></COMPARAM>
    </COMPARAMS>
  </COMPARAM-SUBSET>
</ODX>`)
		add("shared.odx-d", `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc_shared"><SHORT-NAME>SharedDLC</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv_shared"><SHORT-NAME>SharedBV</SHORT-NAME>
        <DIAG-DATA-DICTIONARY-SPEC><DATA-OBJECT-PROPS>
          <DATA-OBJECT-PROP ID="dop_local"><SHORT-NAME>LocalDOP</SHORT-NAME>
            <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
            <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
            <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
          </DATA-OBJECT-PROP>
        </DATA-OBJECT-PROPS></DIAG-DATA-DICTIONARY-SPEC>
        <REQUESTS>
          <REQUEST ID="rq_shared"><SHORT-NAME>RQ_Shared</SHORT-NAME>
            <PARAMS>
              <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
              <PARAM xsi:type="VALUE"><SHORT-NAME>Val</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_local"/></PARAM>
            </PARAMS>
          </REQUEST>
        </REQUESTS>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`)
		add("caller.odx-d", `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc_caller"><SHORT-NAME>CallerDLC</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv_caller"><SHORT-NAME>CallerBV</SHORT-NAME>
        <COMPARAM-REFS>
          <COMPARAM-REF ID-REF="cp_req" DOCREF="CPs" DOCTYPE="COMPARAM-SUBSET"><SIMPLE-VALUE>0x720</SIMPLE-VALUE><PROTOCOL-SNREF SHORT-NAME="ProtoA"/></COMPARAM-REF>
          <COMPARAM-REF ID-REF="cp_resp" DOCREF="CPs" DOCTYPE="COMPARAM-SUBSET"><SIMPLE-VALUE>0x708</SIMPLE-VALUE><PROTOCOL-SNREF SHORT-NAME="ProtoB"/></COMPARAM-REF>
        </COMPARAM-REFS>
        <DIAG-COMMS>
          <DIAG-SERVICE ID="svc_cross"><SHORT-NAME>CrossSvc</SHORT-NAME>
            <REQUEST-REF ID-REF="rq_shared" DOCREF="SharedDLC" DOCTYPE="CONTAINER"/>
          </DIAG-SERVICE>
        </DIAG-COMMS>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`)
		_ = zw.Close()

		r := bytes.NewReader(buf.Bytes())
		doc, err := odx.ParsePDX("cross.pdx", r, int64(r.Len()))
		if err != nil {
			t.Fatalf("ParsePDX: %v", err)
		}
		db, err := doc.Select("CallerBV")
		if err != nil {
			t.Fatalf("Select: %v", err)
		}
		svc, ok := db.ServiceByName("CrossSvc")
		if !ok || svc.Request == nil || svc.Request.CodecError() != nil {
			t.Fatalf("CrossSvc failed cross-container local DOP resolution: err=%v", svc.Request.CodecError())
		}
		pdu, err := svc.Request.Encode(odx.Values{"Val": 7})
		if err != nil || !bytes.Equal(pdu, []byte{0x22, 0x07}) {
			t.Fatalf("CrossSvc encode = %x, %v", pdu, err)
		}

		// Multi-protocol CANConfig must not mix ProtoA and ProtoB.
		if db.CAN.PhysRequestID != nil || db.CAN.PhysResponseID != nil {
			t.Fatalf("multi-protocol db.CAN should remain unset, got %+v", db.CAN)
		}
		canA := db.CANForProtocol("ProtoA")
		canB := db.CANForProtocol("ProtoB")
		if canA.PhysRequestID == nil || *canA.PhysRequestID != 0x720 || canA.PhysResponseID != nil {
			t.Fatalf("CANForProtocol(ProtoA) = %+v", canA)
		}
		if canB.PhysResponseID == nil || *canB.PhysResponseID != 0x708 || canB.PhysRequestID != nil {
			t.Fatalf("CANForProtocol(ProtoB) = %+v", canB)
		}
	})

	t.Run("linear physical signedness, open TEXTTABLE, struct padding, record const, masked consts, NRC-CONST, variable suffix, layout bounds, DID echo", func(t *testing.T) {
		xmlInput := `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc"><SHORT-NAME>Reg</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv"><SHORT-NAME>RegBV</SHORT-NAME>
        <DIAG-DATA-DICTIONARY-SPEC>
          <DATA-OBJECT-PROPS>
            <DATA-OBJECT-PROP ID="dop_u8_to_s32"><SHORT-NAME>U8ToS32</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>LINEAR</CATEGORY>
                <COMPU-INTERNAL-TO-PHYS><COMPU-SCALES><COMPU-SCALE>
                  <COMPU-RATIONAL-COEFFS><COMPU-NUMERATOR><V>-5</V><V>1</V></COMPU-NUMERATOR><COMPU-DENOMINATOR><V>1</V></COMPU-DENOMINATOR></COMPU-RATIONAL-COEFFS>
                </COMPU-SCALE></COMPU-SCALES></COMPU-INTERNAL-TO-PHYS>
              </COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_INT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_open_tt"><SHORT-NAME>OpenTT</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>TEXTTABLE</CATEGORY>
                <COMPU-INTERNAL-TO-PHYS><COMPU-SCALES><COMPU-SCALE>
                  <LOWER-LIMIT INTERVAL-TYPE="OPEN">0</LOWER-LIMIT>
                  <UPPER-LIMIT INTERVAL-TYPE="CLOSED">2</UPPER-LIMIT>
                  <COMPU-CONST><VT>Active</VT></COMPU-CONST>
                </COMPU-SCALE></COMPU-SCALES></COMPU-INTERNAL-TO-PHYS>
              </COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UNICODE2STRING"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_u8"><SHORT-NAME>U8</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_bf_mask"><SHORT-NAME>BFMask</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_BYTEFIELD"><BIT-LENGTH>16</BIT-LENGTH><BIT-MASK>0FF0</BIT-MASK></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_BYTEFIELD"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_var_bf"><SHORT-NAME>VarBF</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="MIN-MAX-LENGTH-TYPE" BASE-DATA-TYPE="A_BYTEFIELD" TERMINATION="END-OF-PDU"><MIN-LENGTH>1</MIN-LENGTH><MAX-LENGTH>8</MAX-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_BYTEFIELD"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_huge"><SHORT-NAME>Huge</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_BYTEFIELD"><BIT-LENGTH>4000000000</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_BYTEFIELD"/>
            </DATA-OBJECT-PROP>
          </DATA-OBJECT-PROPS>
          <STRUCTURES>
            <STRUCTURE ID="st_pad4"><SHORT-NAME>Pad4</SHORT-NAME><BYTE-SIZE>4</BYTE-SIZE>
              <PARAMS><PARAM xsi:type="VALUE"><SHORT-NAME>X</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><DOP-REF ID-REF="dop_u8"/></PARAM></PARAMS>
            </STRUCTURE>
          </STRUCTURES>
        </DIAG-DATA-DICTIONARY-SPEC>
        <DIAG-COMMS>
          <DIAG-SERVICE ID="s_lin_tt"><SHORT-NAME>LinTT</SHORT-NAME><REQUEST-REF ID-REF="rq_lin_tt"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_pad"><SHORT-NAME>Padded</SHORT-NAME><REQUEST-REF ID-REF="rq_pad"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_inter"><SHORT-NAME>Interleaved</SHORT-NAME><REQUEST-REF ID-REF="rq_inter"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_masks"><SHORT-NAME>MaskedConsts</SHORT-NAME><REQUEST-REF ID-REF="rq_masks"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_nrc"><SHORT-NAME>WithNRC</SHORT-NAME><REQUEST-REF ID-REF="rq_pad"/><NEG-RESPONSE-REFS><NEG-RESPONSE-REF ID-REF="nr_31"/></NEG-RESPONSE-REFS></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_varsuf"><SHORT-NAME>VarSuffix</SHORT-NAME><REQUEST-REF ID-REF="rq_varsuf"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_huge"><SHORT-NAME>Huge</SHORT-NAME><REQUEST-REF ID-REF="rq_huge"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_bad_did"><SHORT-NAME>BadDID</SHORT-NAME><REQUEST-REF ID-REF="rq_did"/><POS-RESPONSE-REFS><POS-RESPONSE-REF ID-REF="pr_no_did"/></POS-RESPONSE-REFS></DIAG-SERVICE>
        </DIAG-COMMS>
        <REQUESTS>
          <REQUEST ID="rq_lin_tt"><SHORT-NAME>RQ_LinTT</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>Signed</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_u8_to_s32"/></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>OpenTT</SHORT-NAME><BYTE-POSITION>2</BYTE-POSITION><DOP-REF ID-REF="dop_open_tt"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_pad"><SHORT-NAME>RQ_Pad</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>P</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="st_pad4"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_inter"><SHORT-NAME>RQ_Inter</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>A</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_u8"/></PARAM>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>Mid</SHORT-NAME><BYTE-POSITION>2</BYTE-POSITION><CODED-VALUE>170</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>B</SHORT-NAME><BYTE-POSITION>3</BYTE-POSITION><DOP-REF ID-REF="dop_u8"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_masks"><SHORT-NAME>RQ_Masks</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>Lo</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><CODED-VALUE>250</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH><BIT-MASK>0F</BIT-MASK></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>Hi</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><CODED-VALUE>85</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH><BIT-MASK>F0</BIT-MASK></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>BF</SHORT-NAME><BYTE-POSITION>2</BYTE-POSITION><DOP-REF ID-REF="dop_bf_mask"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_varsuf"><SHORT-NAME>RQ_VarSuf</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>Var</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_var_bf"/></PARAM>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>Suf</SHORT-NAME><BYTE-POSITION>4</BYTE-POSITION><CODED-VALUE>153</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_huge"><SHORT-NAME>RQ_Huge</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>Huge</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_huge"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_did"><SHORT-NAME>RQ_DID</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="ID"><SHORT-NAME>DID</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><CODED-VALUE>4660</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>16</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
          </PARAMS></REQUEST>
        </REQUESTS>
        <POS-RESPONSES>
          <POS-RESPONSE ID="pr_no_did"><SHORT-NAME>PR_NoDID</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>98</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
          </PARAMS></POS-RESPONSE>
        </POS-RESPONSES>
        <NEG-RESPONSES>
          <NEG-RESPONSE ID="nr_31"><SHORT-NAME>NR_31</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>127</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="NRC-CONST"><SHORT-NAME>NRC</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE><CODED-VALUES><CODED-VALUE>49</CODED-VALUE></CODED-VALUES></PARAM>
          </PARAMS></NEG-RESPONSE>
        </NEG-RESPONSES>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`
		doc, err := odx.Parse("reg.odx-d", strings.NewReader(xmlInput))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		db, err := doc.Select("RegBV")
		if err != nil {
			t.Fatalf("Select: %v", err)
		}

		// 1. A_UINT32 -> A_INT32 linear & open TEXTTABLE (0, 2].
		linTT, _ := db.ServiceByName("LinTT")
		pdu, err := linTT.Request.Encode(odx.Values{"Signed": -4, "OpenTT": "Active"})
		if err != nil || !bytes.Equal(pdu, []byte{0x2e, 0x01, 0x01}) {
			t.Fatalf("LinTT encode = %x, %v; want 2e0101", pdu, err)
		}
		dec, err := linTT.Request.Decode(pdu)
		if err != nil || dec["Signed"] != int64(-4) || dec["OpenTT"] != "Active" {
			t.Fatalf("LinTT decode = %#v, %v", dec, err)
		}
		if _, err := linTT.Request.Decode([]byte{0x2e, 0x01, 0x00}); err == nil {
			t.Fatal("open TEXTTABLE lower bound (0, 2] must reject raw 0")
		}

		// 2. Trailing STRUCTURE BYTE-SIZE padding preserved in Record.Encode/Decode.
		padded, _ := db.ServiceByName("Padded")
		recBytes, err := padded.Request.Record.Encode(odx.Values{"X": 9})
		if err != nil || !bytes.Equal(recBytes, []byte{0x09, 0x00, 0x00, 0x00}) {
			t.Fatalf("Padded record encode = %x, %v; want 09000000", recBytes, err)
		}
		if dec, err := padded.Request.Record.Decode(recBytes); err != nil || dec["X"] != uint64(9) {
			t.Fatalf("Padded record decode = %#v, %v", dec, err)
		}

		// 3. Interleaved constant preserved in Record.Encode and validated in Record.Decode.
		inter, _ := db.ServiceByName("Interleaved")
		irec, err := inter.Request.Record.Encode(odx.Values{"A": 1, "B": 2})
		if err != nil || !bytes.Equal(irec, []byte{0x01, 0xaa, 0x02}) {
			t.Fatalf("Interleaved record encode = %x, %v; want 01aa02", irec, err)
		}
		if _, err := inter.Request.Record.Decode([]byte{0x01, 0x00, 0x02}); err == nil {
			t.Fatal("Interleaved record decode should reject wrong constant byte")
		}

		// 4. Masked CODED-CONSTs sharing one byte + A_BYTEFIELD BIT-MASK.
		masks, _ := db.ServiceByName("MaskedConsts")
		mpdu, err := masks.Request.Encode(odx.Values{"BF": []byte{0xff, 0xff}})
		if err != nil || !bytes.Equal(mpdu, []byte{0x2e, 0x5a, 0x0f, 0xf0}) {
			t.Fatalf("MaskedConsts encode = %x, %v; want 2e5a0ff0", mpdu, err)
		}
		mdec, err := masks.Request.Decode([]byte{0x2e, 0x5a, 0xab, 0xcd})
		if err != nil || !bytes.Equal(mdec["BF"].([]byte), []byte{0x0b, 0xc0}) {
			t.Fatalf("MaskedConsts decode = %#v, %v", mdec, err)
		}

		// 5. NRC-CONST enforces allowed code set and encodes single allowed code.
		nrcSvc, _ := db.ServiceByName("WithNRC")
		nr := nrcSvc.NegativeResponses[0]
		if npdu, err := nr.Encode(odx.Values{}); err != nil || !bytes.Equal(npdu, []byte{0x7f, 0x31}) {
			t.Fatalf("NRC encode = %x, %v; want 7f31", npdu, err)
		}
		if _, err := nr.Decode([]byte{0x7f, 0x31}); err != nil {
			t.Fatalf("NRC decode allowed 0x31: %v", err)
		}
		if _, err := nr.Decode([]byte{0x7f, 0x13}); err == nil {
			t.Fatal("NRC decode must reject disallowed code 0x13")
		}

		// 6. Fixed suffix after variable-length field rejected at codec compile.
		varsuf, _ := db.ServiceByName("VarSuffix")
		if varsuf.Request.CodecError() == nil {
			t.Fatal("expected codec error for fixed suffix after variable-length field")
		}

		// 7. Huge bit-length rejected cleanly without panic/OOM.
		huge, _ := db.ServiceByName("Huge")
		if !errors.Is(huge.Request.CodecError(), odx.ErrUnsupported) {
			t.Fatalf("Huge codec err = %v, want ErrUnsupported", huge.Request.CodecError())
		}

		// 8. DID discovery must skip service whose positive response omits DID echo.
		if _, ok := db.DIDByIdentifier(0x1234); ok {
			t.Fatal("BadDID should not be cataloged in DIDs when POS-RESPONSE omits DID echo")
		}
	})

	t.Run("nested MaxUint64 offset, nested var+reserved, LE masked bytefield const, unsigned linear neg, inf TEXTTABLE, straddling const, masked DID", func(t *testing.T) {
		xmlInput := `<?xml version="1.0" encoding="UTF-8"?>
<ODX MODEL-VERSION="2.2.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <DIAG-LAYER-CONTAINER ID="dlc"><SHORT-NAME>Reg2</SHORT-NAME>
    <BASE-VARIANTS>
      <BASE-VARIANT ID="bv"><SHORT-NAME>Reg2BV</SHORT-NAME>
        <DIAG-DATA-DICTIONARY-SPEC>
          <DATA-OBJECT-PROPS>
            <DATA-OBJECT-PROP ID="dop_u8"><SHORT-NAME>U8</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_u8_hi"><SHORT-NAME>U8Hi</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH><BIT-MASK>F0</BIT-MASK></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_u8_to_u32"><SHORT-NAME>U8ToU32</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>LINEAR</CATEGORY>
                <COMPU-INTERNAL-TO-PHYS><COMPU-SCALES><COMPU-SCALE>
                  <COMPU-RATIONAL-COEFFS><COMPU-NUMERATOR><V>-5</V><V>1</V></COMPU-NUMERATOR><COMPU-DENOMINATOR><V>1</V></COMPU-DENOMINATOR></COMPU-RATIONAL-COEFFS>
                </COMPU-SCALE></COMPU-SCALES></COMPU-INTERNAL-TO-PHYS>
              </COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UINT32"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_inf_tt"><SHORT-NAME>InfTT</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>TEXTTABLE</CATEGORY>
                <COMPU-INTERNAL-TO-PHYS><COMPU-SCALES><COMPU-SCALE>
                  <LOWER-LIMIT>10</LOWER-LIMIT>
                  <UPPER-LIMIT INTERVAL-TYPE="INFINITE"/>
                  <COMPU-CONST><VT>High</VT></COMPU-CONST>
                </COMPU-SCALE></COMPU-SCALES></COMPU-INTERNAL-TO-PHYS>
              </COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>64</BIT-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_UNICODE2STRING"/>
            </DATA-OBJECT-PROP>
            <DATA-OBJECT-PROP ID="dop_var"><SHORT-NAME>Var</SHORT-NAME>
              <COMPU-METHOD><CATEGORY>IDENTICAL</CATEGORY></COMPU-METHOD>
              <DIAG-CODED-TYPE xsi:type="MIN-MAX-LENGTH-TYPE" BASE-DATA-TYPE="A_BYTEFIELD" TERMINATION="END-OF-PDU"><MIN-LENGTH>1</MIN-LENGTH><MAX-LENGTH>4</MAX-LENGTH></DIAG-CODED-TYPE>
              <PHYSICAL-TYPE BASE-DATA-TYPE="A_BYTEFIELD"/>
            </DATA-OBJECT-PROP>
          </DATA-OBJECT-PROPS>
          <STRUCTURES>
            <STRUCTURE ID="st_wrap"><SHORT-NAME>Wrap</SHORT-NAME>
              <PARAMS><PARAM xsi:type="VALUE"><SHORT-NAME>W</SHORT-NAME><BYTE-POSITION>18446744073709551615</BYTE-POSITION><DOP-REF ID-REF="dop_u8"/></PARAM></PARAMS>
            </STRUCTURE>
            <STRUCTURE ID="st_var_res"><SHORT-NAME>VarRes</SHORT-NAME>
              <PARAMS>
                <PARAM xsi:type="VALUE"><SHORT-NAME>V</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><DOP-REF ID-REF="dop_var"/></PARAM>
                <PARAM xsi:type="RESERVED"><SHORT-NAME>Pad</SHORT-NAME><BYTE-POSITION>3</BYTE-POSITION><BIT-LENGTH>8</BIT-LENGTH></PARAM>
              </PARAMS>
            </STRUCTURE>
          </STRUCTURES>
        </DIAG-DATA-DICTIONARY-SPEC>
        <DIAG-COMMS>
          <DIAG-SERVICE ID="s_wrap"><SHORT-NAME>Wrap</SHORT-NAME><REQUEST-REF ID-REF="rq_wrap"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_var_res"><SHORT-NAME>VarRes</SHORT-NAME><REQUEST-REF ID-REF="rq_var_res"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_le_bf"><SHORT-NAME>LEBFConst</SHORT-NAME><REQUEST-REF ID-REF="rq_le_bf"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_ul_inf"><SHORT-NAME>ULInf</SHORT-NAME><REQUEST-REF ID-REF="rq_ul_inf"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_straddle"><SHORT-NAME>Straddle</SHORT-NAME><REQUEST-REF ID-REF="rq_straddle"/></DIAG-SERVICE>
          <DIAG-SERVICE ID="s_mask_did"><SHORT-NAME>MaskDID</SHORT-NAME><REQUEST-REF ID-REF="rq_mask_did"/></DIAG-SERVICE>
        </DIAG-COMMS>
        <REQUESTS>
          <REQUEST ID="rq_wrap"><SHORT-NAME>RQ_Wrap</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>S</SHORT-NAME><BYTE-POSITION>2</BYTE-POSITION><DOP-REF ID-REF="st_wrap"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_var_res"><SHORT-NAME>RQ_VarRes</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>S</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="st_var_res"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_le_bf"><SHORT-NAME>RQ_LEBF</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>Tag</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><CODED-VALUE>ABCD</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_BYTEFIELD" IS-HIGHLOW-BYTE-ORDER="false"><BIT-LENGTH>16</BIT-LENGTH><BIT-MASK>FF00</BIT-MASK></DIAG-CODED-TYPE></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_ul_inf"><SHORT-NAME>RQ_ULInf</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>46</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>UL</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_u8_to_u32"/></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>Inf</SHORT-NAME><BYTE-POSITION>2</BYTE-POSITION><DOP-REF ID-REF="dop_inf_tt"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_straddle"><SHORT-NAME>RQ_Straddle</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST"><SHORT-NAME>Hdr</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>8717</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>16</BIT-LENGTH><BIT-MASK>FF0F</BIT-MASK></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="VALUE"><SHORT-NAME>HiNib</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><DOP-REF ID-REF="dop_u8_hi"/></PARAM>
          </PARAMS></REQUEST>
          <REQUEST ID="rq_mask_did"><SHORT-NAME>RQ_MaskDID</SHORT-NAME><PARAMS>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="SERVICE-ID"><SHORT-NAME>SID</SHORT-NAME><BYTE-POSITION>0</BYTE-POSITION><CODED-VALUE>34</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>8</BIT-LENGTH></DIAG-CODED-TYPE></PARAM>
            <PARAM xsi:type="CODED-CONST" SEMANTIC="ID"><SHORT-NAME>DID</SHORT-NAME><BYTE-POSITION>1</BYTE-POSITION><CODED-VALUE>61584</CODED-VALUE><DIAG-CODED-TYPE xsi:type="STANDARD-LENGTH-TYPE" BASE-DATA-TYPE="A_UINT32"><BIT-LENGTH>16</BIT-LENGTH><BIT-MASK>F0FF</BIT-MASK></DIAG-CODED-TYPE></PARAM>
          </PARAMS></REQUEST>
        </REQUESTS>
      </BASE-VARIANT>
    </BASE-VARIANTS>
  </DIAG-LAYER-CONTAINER>
</ODX>`
		doc, err := odx.Parse("reg2.odx-d", strings.NewReader(xmlInput))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		db, err := doc.Select("Reg2BV")
		if err != nil {
			t.Fatalf("Select: %v", err)
		}

		// 1. MaxUint64 nested BYTE-POSITION rejected cleanly.
		wrapSvc, _ := db.ServiceByName("Wrap")
		if !errors.Is(wrapSvc.Request.Err, odx.ErrUnsupported) {
			t.Fatalf("Wrap err = %v, want ErrUnsupported", wrapSvc.Request.Err)
		}
		// 2. Nested STRUCTURE variable + trailing RESERVED rejected cleanly.
		varResSvc, _ := db.ServiceByName("VarRes")
		if !errors.Is(varResSvc.Request.Err, odx.ErrUnsupported) {
			t.Fatalf("VarRes err = %v, want ErrUnsupported", varResSvc.Request.Err)
		}
		// 3. Little-endian A_BYTEFIELD masked CODED-CONST preserves big-endian mask (AB00).
		leBF, _ := db.ServiceByName("LEBFConst")
		pdu, err := leBF.Request.Encode(odx.Values{})
		if err != nil || !bytes.Equal(pdu, []byte{0x2e, 0xab, 0x00}) {
			t.Fatalf("LEBFConst encode = %x, %v; want 2eab00", pdu, err)
		}
		// 4. Unsigned LINEAR rejects negative physical value on encode; infinite TEXTTABLE matches 1<<63.
		ulInf, _ := db.ServiceByName("ULInf")
		if _, err := ulInf.Request.Encode(odx.Values{"UL": -4, "Inf": "High"}); err == nil {
			t.Fatal("unsigned physical LINEAR must reject negative physical value on encode")
		}
		dec, err := ulInf.Request.Decode([]byte{0x2e, 0x05, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
		if err != nil || dec["UL"] != uint64(0) || dec["Inf"] != "High" {
			t.Fatalf("ULInf decode = %#v, %v", dec, err)
		}
		// 5. Masked constant straddling PrefixLength is preserved in Record.Encode.
		straddle, _ := db.ServiceByName("Straddle")
		if straddle.Request.PrefixLength != 0 {
			t.Fatalf("Straddle PrefixLength = %d, want 0", straddle.Request.PrefixLength)
		}
		sRec, err := straddle.Request.Record.Encode(odx.Values{"HiNib": 0x30})
		sMsg, err2 := straddle.Request.Encode(odx.Values{"HiNib": 0x30})
		if err != nil || err2 != nil || !bytes.Equal(sRec, []byte{0x22, 0x3d}) || !bytes.Equal(sRec, sMsg) {
			t.Fatalf("Straddle rec=%x (%v) msg=%x (%v), want 223d", sRec, err, sMsg, err2)
		}
		// 6. Partially masked DID must not be cataloged as fixed DID.
		if _, ok := db.DIDByIdentifier(0xf090); ok {
			t.Fatal("partially masked DID 0xf090 should not enter Database.DIDs")
		}
	})
}
