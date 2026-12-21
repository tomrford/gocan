package mf4_test

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/mf4"
)

func TestWriterReaderRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name        string
		compression bool
	}{
		{"plain", false},
		{"compressed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFile(t)
			dbc1 := []byte("BU_: ECU\nBO_ 291 Status: 8 ECU\n SG_ Value : 0|8@1+ (0.5,-10) [-10|117.5] \"V\" ECU\n")
			dbc2 := []byte("BU_: ECU\nBO_ 292 Second: 8 ECU\n SG_ Value : 0|8@1+ (2,0) [0|510] \"V\" ECU\n")

			w, err := mf4.NewWriter(f, mf4.Config{
				Compression: tc.compression,
				ToolName:    "BOOST",
				ToolVersion: "2.1.0",
				Comment:     "Bench capture",
				Properties:  map[string]string{"vehicle": "proto-3", "run": "42"},
				BusNames:    map[gocan.BusID]string{1: "Powertrain", 300: "Chassis"},
				Databases: []mf4.Database{
					{Bus: 1, Name: "bus1.dbc", Data: dbc1},
					{Bus: 300, Name: "bus300.dbc", Data: dbc2},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			src := gocan.NewCapture()
			fdData := make([]byte, 64)
			for i := range fdData {
				fdData[i] = byte(i)
			}
			f1 := frame(1, 0, 0x123, 0, 1, 2, 3, 4, 5, 6, 7, 8)
			f2 := frame(300, 2*time.Millisecond, 0x1ABCDE, gocan.FrameExtended|gocan.FrameFD|gocan.FrameBitRateSwitch|gocan.FrameErrorStateIndicator, fdData...)
			f2.Direction = gocan.DirectionTransmit
			rem, err := gocan.NewRemoteFrame(0x456, 5, false)
			if err != nil {
				t.Fatal(err)
			}
			f3 := gocan.FrameEvent{Bus: 1, Timestamp: start.Add(4 * time.Millisecond), Direction: gocan.DirectionTransmit, Frame: rem}

			ev1, err := gocan.NewControllerStateEvent(1, start.Add(1*time.Millisecond), gocan.ControllerWarning, 96, 12, true)
			if err != nil {
				t.Fatal(err)
			}
			ev2, err := gocan.NewErrorFrameEvent(300, start.Add(3*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			ev3, err := gocan.NewReceiveOverrunEvent(1, start.Add(5*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			ev4, err := gocan.NewControllerStateEvent(300, start.Add(6*time.Millisecond), gocan.ControllerBusOff, 0, 0, false)
			if err != nil {
				t.Fatal(err)
			}

			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(src.Append(f1))
			must(src.AppendEvent(ev1))
			must(src.Append(f2))
			must(src.AppendEvent(ev2))
			must(src.Append(f3))
			must(src.AppendEvent(ev3))
			must(src.AppendEvent(ev4))

			if _, err := src.WriteRecords(gocan.Range{}, w); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			gotCap, meta, err := mf4.Load(f, info.Size(), mf4.ReadOptions{})
			if err != nil {
				t.Fatalf("mf4.Load: %v", err)
			}

			if !meta.HasStartTime || !meta.StartTime.Equal(start) {
				t.Fatalf("StartTime = (%v, %t), want (%v, true)", meta.StartTime, meta.HasStartTime, start)
			}
			if meta.ToolName != "BOOST" || meta.ToolVersion != "2.1.0" {
				t.Fatalf("tool = (%q, %q), want (BOOST, 2.1.0)", meta.ToolName, meta.ToolVersion)
			}
			if meta.Comment != "Bench capture" || meta.Properties["vehicle"] != "proto-3" || meta.Properties["run"] != "42" {
				t.Fatalf("comment/props = (%q, %+v)", meta.Comment, meta.Properties)
			}
			wantBuses := []mf4.BusInfo{{ID: 1, Name: "Powertrain"}, {ID: 300, Name: "Chassis"}}
			if !slices.Equal(meta.Buses, wantBuses) {
				t.Fatalf("Buses = %+v, want %+v", meta.Buses, wantBuses)
			}
			if len(meta.Databases) != 2 ||
				meta.Databases[0].Bus != 1 || meta.Databases[0].Name != "bus1.dbc" || !bytes.Equal(meta.Databases[0].Data, dbc1) ||
				meta.Databases[1].Bus != 300 || meta.Databases[1].Name != "bus300.dbc" || !bytes.Equal(meta.Databases[1].Data, dbc2) {
				t.Fatalf("Databases mismatch: %+v", meta.Databases)
			}
			if len(meta.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %+v", meta.Diagnostics)
			}

			// Verify chronological order across frames and events together.
			type rec struct {
				ts      time.Time
				isEvent bool
			}
			var order []rec
			_, err = gotCap.WriteRecords(gocan.Range{}, recordRecorder{
				onFrame: func(fe gocan.FrameEvent) { order = append(order, rec{fe.Timestamp, false}) },
				onEvent: func(ev gocan.Event) { order = append(order, rec{ev.Timestamp, true}) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(order) != 7 {
				t.Fatalf("total records = %d, want 7", len(order))
			}
			for i := 1; i < len(order); i++ {
				if order[i].ts.Before(order[i-1].ts) {
					t.Fatalf("records out of chronological order at %d: %v < %v", i, order[i].ts, order[i-1].ts)
				}
			}

			fSeq, _, _ := gotCap.Frames(gocan.Range{})
			gotFrames := slices.Collect(fSeq)
			wantFrames := []gocan.FrameEvent{f1, f2, f3}
			if !slices.Equal(gotFrames, wantFrames) {
				t.Fatalf("frames mismatch:\n got: %+v\nwant: %+v", gotFrames, wantFrames)
			}
			eSeq, _, _ := gotCap.Events(gocan.Range{})
			gotEvents := slices.Collect(eSeq)
			wantEvents := []gocan.Event{ev1, ev2, ev3, ev4}
			if !slices.Equal(gotEvents, wantEvents) {
				t.Fatalf("events mismatch:\n got: %+v\nwant: %+v", gotEvents, wantEvents)
			}

			// A marker of a kind the writer never makes, such as a user note
			// on the same bus, is not a bus event.
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			marker := []byte("CAN300 (Chassis) error observation")
			note := make([]byte, len(marker))
			copy(note, "CAN300 ignition key on")
			if bytes.Count(data, marker) != 1 {
				t.Fatalf("file holds %d %q markers, want 1", bytes.Count(data, marker), marker)
			}
			data = bytes.Replace(data, marker, note, 1)
			noted, meta, err := mf4.Load(bytes.NewReader(data), int64(len(data)), mf4.ReadOptions{})
			if err != nil {
				t.Fatalf("mf4.Load with a foreign marker: %v", err)
			}
			eSeq, _, _ = noted.Events(gocan.Range{})
			gotEvents = slices.Collect(eSeq)
			wantEvents = []gocan.Event{ev1, ev3, ev4}
			if !slices.Equal(gotEvents, wantEvents) || len(meta.Diagnostics) != 0 {
				t.Fatalf("events with a foreign marker = %+v (diagnostics %+v), want %+v", gotEvents, meta.Diagnostics, wantEvents)
			}
		})
	}
}

type recordRecorder struct {
	onFrame func(gocan.FrameEvent)
	onEvent func(gocan.Event)
}

func (r recordRecorder) WriteFrame(f gocan.FrameEvent) error { r.onFrame(f); return nil }
func (r recordRecorder) WriteEvent(e gocan.Event) error      { r.onEvent(e); return nil }

func TestTimeMasterConversions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   byte
		values []float64
		wantMS []int64
	}{
		{"linear", 1, []float64{0, .001}, []int64{0, 1, 2, 3, 4}},
		{"rational", 2, []float64{1, 1, 2, 0, 0, 1000}, []int64{2, 4, 8, 14, 22}},
		{"interpolated", 4, []float64{1, .010, 3, .030}, []int64{10, 10, 20, 30, 30}},
		{"nearest", 5, []float64{1, .010, 3, .030}, []int64{10, 10, 10, 30, 30}},
		{"unsupported", 3, nil, nil},
		{"missing_coefficient", 2, []float64{0, 1}, nil},
		{"unpaired_table", 4, []float64{1, .010, 3}, nil},
		{"unordered_table", 5, []float64{3, .010, 1, .030}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newMDFTestBuilder(nil)
			cc := make([]byte, 24)
			cc[0] = tc.kind
			binary.LittleEndian.PutUint16(cc[6:], uint16(len(tc.values)))
			for _, value := range tc.values {
				cc = binary.LittleEndian.AppendUint64(cc, math.Float64bits(value))
			}
			conversion := b.block("##CC", make([]uint64, 4), cc)
			// Each row holds a raw time, bus, identifier and zero DLC.
			dlc := b.cn("CAN_DataFrame.DLC", 0, 0, 0, 0, 0, 0, 0, 3, 8, 0, 0)
			id := b.cn("CAN_DataFrame.ID", dlc, 0, 0, 0, 0, 0, 0, 2, 8, 0, 0)
			bus := b.cn("CAN_DataFrame.BusChannel", id, 0, 0, 0, 0, 0, 0, 1, 8, 0, 0)
			frame := b.cn("CAN_DataFrame", 0, bus, 0, 0, 0, 0, 10, 1, 24, 0, 0)
			master := b.cn("time", frame, 0, 0, 0, 2, 1, 0, 0, 8, 0, 0)
			binary.LittleEndian.PutUint64(b.buf.Bytes()[master+24+4*8:], conversion)
			group := make([]byte, 32)
			group[8], group[16], group[18], group[24] = 5, 6, '.', 4
			cg := b.block("##CG", []uint64{0, master, b.text("CAN_DataFrame"), 0, 0, 0}, group)
			var rows []byte
			for i := range byte(5) {
				rows = append(rows, i, 1, i+10, 0)
			}
			data := b.block("##DT", nil, rows)
			raw := b.finish(b.block("##DG", []uint64{0, cg, data, 0}, make([]byte, 8)))
			capture, meta, err := mf4.Load(bytes.NewReader(raw), int64(len(raw)), mf4.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantMS == nil {
				want := "invalid time conversion type "
				if tc.kind == 3 {
					want = "unsupported time conversion type "
				}
				if capture.Len() != 0 || len(meta.Diagnostics) != 1 || !strings.Contains(meta.Diagnostics[0].Message, want+strconv.Itoa(int(tc.kind))) {
					t.Fatalf("records = %d, diagnostics = %v", capture.Len(), meta.Diagnostics)
				}
				return
			}
			frames, _, err := capture.Frames(gocan.Range{})
			if err != nil || capture.Len() != len(tc.wantMS) || len(meta.Diagnostics) != 0 {
				t.Fatalf("records = %d, diagnostics = %v, err = %v", capture.Len(), meta.Diagnostics, err)
			}
			for i, event := range slices.Collect(frames) {
				if event.Frame.ID != uint32(i+10) || !event.Timestamp.Equal(time.UnixMilli(tc.wantMS[i])) {
					t.Fatalf("frame %d = %+v, want %d ms", i, event, tc.wantMS[i])
				}
			}
		})
	}
}

func TestReaderErrorsLimitsAndAdvancedBlocks(t *testing.T) {
	t.Run("unfinalized_and_version_errors", func(t *testing.T) {
		f := newFile(t)
		w, err := mf4.NewWriter(f, mf4.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WriteFrame(frame(1, 0, 0x100, 0, 1, 2)); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		info, _ := f.Stat()
		if _, _, err := mf4.Load(f, info.Size(), mf4.ReadOptions{}); !errors.Is(err, mf4.ErrUnfinalized) {
			t.Fatalf("unfinalized err = %v, want ErrUnfinalized", err)
		}

		v3 := make([]byte, 128)
		copy(v3[0:], "MDF     ")
		copy(v3[8:], "3.30    ")
		if _, _, err := mf4.Load(bytes.NewReader(v3), int64(len(v3)), mf4.ReadOptions{}); !errors.Is(err, mf4.ErrUnsupportedVersion) {
			t.Fatalf("v3 err = %v, want ErrUnsupportedVersion", err)
		}
	})

	t.Run("data_limit_exceeded", func(t *testing.T) {
		f := newFile(t)
		w, err := mf4.NewWriter(f, mf4.Config{Compression: true})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 20 {
			if err := w.WriteFrame(frame(1, time.Duration(i)*time.Millisecond, 0x100, 0, 1, 2, 3, 4, 5, 6, 7, 8)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		info, _ := f.Stat()
		if _, _, err := mf4.Load(f, info.Size(), mf4.ReadOptions{MaxDataBytes: 100}); !errors.Is(err, mf4.ErrLimitExceeded) {
			t.Fatalf("MaxDataBytes err = %v, want ErrLimitExceeded", err)
		}
	})

	t.Run("transposed_dz_vlsd_multi_dg_and_decoded_diagnostic", func(t *testing.T) {
		raw := buildSyntheticAdvancedMF4(t)
		cap, meta, err := mf4.Load(bytes.NewReader(raw), int64(len(raw)), mf4.ReadOptions{})
		if err != nil {
			t.Fatalf("mf4.Load synthetic: %v", err)
		}
		// Header had zero start time -> anchored at Unix epoch.
		if meta.HasStartTime || !meta.StartTime.Equal(time.Unix(0, 0).UTC()) {
			t.Fatalf("StartTime = (%v, %t), want Unix epoch false", meta.StartTime, meta.HasStartTime)
		}
		// Must have emitted a diagnostic for the decoded non-bus-logging group.
		if len(meta.Diagnostics) == 0 {
			t.Fatal("expected diagnostic for skipped decoded channel group")
		}

		fSeq, _, _ := cap.Frames(gocan.Range{})
		frames := slices.Collect(fSeq)
		// DG1 (transposed DZ, Bus 1) has frames at 10ms and 30ms;
		// DG2 (VLSD SD, Bus 2) has a 12-byte CAN FD frame at 20ms.
		// K-way merge must yield [10ms (bus 1), 20ms (bus 2), 30ms (bus 1)].
		if len(frames) != 3 {
			t.Fatalf("frames len = %d, want 3: %+v", len(frames), frames)
		}
		wantOrder := []struct {
			bus gocan.BusID
			ms  int64
			id  uint32
		}{
			{1, 10, 0x111},
			{2, 20, 0x222},
			{1, 30, 0x111},
		}
		for i, want := range wantOrder {
			if frames[i].Bus != want.bus || frames[i].Timestamp.UnixMilli() != want.ms || frames[i].Frame.ID != want.id {
				t.Fatalf("frame[%d] = (bus=%d, ms=%d, id=%#x), want %+v", i, frames[i].Bus, frames[i].Timestamp.UnixMilli(), frames[i].Frame.ID, want)
			}
		}
		// Verify VLSD 12-byte CAN FD payload on frame[1].
		if !frames[1].Frame.Flags.Has(gocan.FrameFD) || frames[1].Frame.DataLength() != 12 {
			t.Fatalf("frame[1] not 12-byte FD: %+v", frames[1].Frame)
		}
		for i := range 12 {
			if frames[1].Frame.Data[i] != byte(0xA0+i) {
				t.Fatalf("frame[1].Data[%d] = %#x, want %#x", i, frames[1].Frame.Data[i], byte(0xA0+i))
			}
		}
	})

	t.Run("vlsd_sibling_cg_text_dir_local_time_and_invalidation", func(t *testing.T) {
		raw := buildSyntheticSiblingVLSDMF4(t)
		loc := time.FixedZone("CET", 3600)
		cap, meta, err := mf4.Load(bytes.NewReader(raw), int64(len(raw)), mf4.ReadOptions{Location: loc})
		if err != nil {
			t.Fatalf("mf4.Load sibling VLSD: %v", err)
		}
		// Header stored 2026-06-01 12:00:00 in local time (CET = UTC+1) -> 11:00:00Z.
		wantStart := time.Date(2026, time.June, 1, 11, 0, 0, 0, time.UTC)
		if !meta.HasStartTime || !meta.StartTime.Equal(wantStart) {
			t.Fatalf("StartTime = (%v, %t), want (%v, true)", meta.StartTime, meta.HasStartTime, wantStart)
		}
		// Records 0 and 1 (valid, at VLSD offsets 0 and 8) emitted; Record 2 (DataBytes invalidation bit set) skipped.
		fSeq, _, _ := cap.Frames(gocan.Range{})
		frames := slices.Collect(fSeq)
		if len(frames) != 2 {
			t.Fatalf("frames len = %d, want 2 (diagnostics: %+v)", len(frames), meta.Diagnostics)
		}
		if frames[0].Direction != gocan.DirectionTransmit || frames[1].Direction != gocan.DirectionTransmit {
			t.Fatalf("text Dir = (%v, %v), want DirectionTransmit", frames[0].Direction, frames[1].Direction)
		}
		if frames[0].Frame.DataLength() != 4 || !bytes.Equal(frames[0].Frame.Data[:4], []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
			t.Fatalf("VLSD sibling CG payload[0] = %x, want deadbeef", frames[0].Frame.Data[:frames[0].Frame.DataLength()])
		}
		if frames[1].Frame.DataLength() != 4 || !bytes.Equal(frames[1].Frame.Data[:4], []byte{0x11, 0x22, 0x33, 0x44}) {
			t.Fatalf("VLSD sibling CG payload[1] (nonzero offset) = %x, want 11223344", frames[1].Frame.Data[:frames[1].Frame.DataLength()])
		}
		if len(meta.Diagnostics) == 0 {
			t.Fatal("expected diagnostic for invalidated DataBytes channel")
		}
	})

	t.Run("mlsd_no_edl_dlc9_bad_non_master_cc_and_malformed_containers", func(t *testing.T) {
		// MLSD DataBytes (channelType=5) + classical DLC=9/DataLength=8 without EDL +
		// unrelated decoded channel with a broken CC block + zero-row DZ transposition.
		b := newMDFTestBuilder(nil)
		badCC := b.block("##CC", make([]uint64, 4), []byte{1, 0, 0, 0, 0, 0, 5, 0}) // truncated linear CC
		decSigData := make([]byte, 72)
		decSigData[2] = 4
		binary.LittleEndian.PutUint32(decSigData[4:], 8)
		binary.LittleEndian.PutUint32(decSigData[8:], 64)
		decSig := b.block("##CN", []uint64{0, 0, b.text("Unrelated"), 0, badCC, 0, 0, 0}, decSigData)
		decTime := b.cn("time", decSig, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)
		// Zero-row DZ transposition (rowSize=1<<20 on 4-byte payload) must return promptly.
		var zbuf bytes.Buffer
		zw := zlib.NewWriter(&zbuf)
		_, _ = zw.Write([]byte{1, 2, 3, 4})
		_ = zw.Close()
		dzData := make([]byte, 24+zbuf.Len())
		copy(dzData[0:2], "DT")
		dzData[2] = 1
		binary.LittleEndian.PutUint32(dzData[4:8], 1<<20)
		binary.LittleEndian.PutUint64(dzData[8:16], 4)
		binary.LittleEndian.PutUint64(dzData[16:24], uint64(zbuf.Len()))
		copy(dzData[24:], zbuf.Bytes())
		dzEmpty := b.block("##DZ", nil, dzData)
		cgDecData := make([]byte, 32)
		binary.LittleEndian.PutUint32(cgDecData[24:], 16)
		cgDec := b.block("##CG", []uint64{0, decTime, b.text("Decoded"), 0, 0, 0}, cgDecData)
		dgDec := b.block("##DG", []uint64{0, cgDec, dzEmpty, 0}, make([]byte, 8))

		// CAN_DataFrame with MLSD DataBytes (cn_type=5, cn_data -> cnLen) and no EDL channel.
		// Record (24 bytes): time(0..8), Bus(8..10), ID(10..14), DLC(14), DataLength(15), DataBytes(16..24)
		si := b.block("##SI", []uint64{b.text("CAN1"), b.text("CAN1"), 0}, []byte{2, 2, 0, 0, 0, 0, 0, 0})
		cnLen := b.cn("CAN_DataFrame.DataLength", 0, 0, 0, 0, 0, 0, 0, 15, 8, 1<<10, 0)
		cnData := b.cn("CAN_DataFrame.DataBytes", cnLen, 0, 0, cnLen, 5, 0, 10, 16, 64, 1<<10, 0)
		cnDLC := b.cn("CAN_DataFrame.DLC", cnData, 0, 0, 0, 0, 0, 0, 14, 8, 1<<10, 0)
		cnID := b.cn("CAN_DataFrame.ID", cnDLC, 0, 0, 0, 0, 0, 0, 10, 32, 1<<10, 0)
		cnBus := b.cn("CAN_DataFrame.BusChannel", cnID, 0, 0, 0, 0, 0, 0, 8, 16, 1<<10, 0)
		cnStruct := b.cn("CAN_DataFrame", 0, cnBus, si, 0, 0, 0, 10, 8, 16*8, 1<<10, 0)
		cnTime := b.cn("time", cnStruct, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)

		rec := make([]byte, 24)
		binary.LittleEndian.PutUint64(rec[0:], math.Float64bits(0.010))
		binary.LittleEndian.PutUint16(rec[8:], 1)
		binary.LittleEndian.PutUint32(rec[10:], 0x321)
		rec[14] = 9 // Classical CAN DLC 9 with DataLength=8 (no EDL)
		rec[15] = 8
		copy(rec[16:24], []byte{1, 2, 3, 4, 5, 6, 7, 8})
		dt := b.block("##DT", nil, rec)
		cgData := make([]byte, 32)
		binary.LittleEndian.PutUint64(cgData[8:], 1)
		binary.LittleEndian.PutUint16(cgData[16:], 0x06)
		binary.LittleEndian.PutUint16(cgData[18:], '.')
		binary.LittleEndian.PutUint32(cgData[24:], uint32(len(rec)))
		cg := b.block("##CG", []uint64{0, cnTime, b.text("CAN_DataFrame"), si, 0, 0}, cgData)
		dg := b.block("##DG", []uint64{dgDec, cg, dt, 0}, make([]byte, 8))
		img := b.finish(dg)

		cap, meta, err := mf4.Load(bytes.NewReader(img), int64(len(img)), mf4.ReadOptions{})
		if err != nil {
			t.Fatalf("mf4.Load MLSD/DLC9: %v", err)
		}
		fSeq, _, _ := cap.Frames(gocan.Range{})
		frames := slices.Collect(fSeq)
		if len(frames) != 1 || frames[0].Frame.Flags.Has(gocan.FrameFD) || frames[0].Frame.DLC != 9 ||
			!bytes.Equal(frames[0].Frame.Data[:8], []byte{1, 2, 3, 4, 5, 6, 7, 8}) {
			t.Fatalf("MLSD/DLC9 frames = %+v (diags=%+v)", frames, meta.Diagnostics)
		}

		// Nested DL inside DL must be rejected with ErrInvalidFormat (no stack recursion).
		b2 := newMDFTestBuilder(nil)
		innerDT := b2.block("##DT", nil, rec)
		innerDL := b2.block("##DL", []uint64{0, innerDT}, make([]byte, 16))
		outerDL := b2.block("##DL", []uint64{0, innerDL}, make([]byte, 16))
		si2 := b2.block("##SI", []uint64{b2.text("CAN1"), b2.text("CAN1"), 0}, []byte{2, 2, 0, 0, 0, 0, 0, 0})
		cn2Len := b2.cn("CAN_DataFrame.DataLength", 0, 0, 0, 0, 0, 0, 0, 15, 8, 1<<10, 0)
		cn2Data := b2.cn("CAN_DataFrame.DataBytes", cn2Len, 0, 0, 0, 0, 0, 10, 16, 64, 1<<10, 0)
		cn2ID := b2.cn("CAN_DataFrame.ID", cn2Data, 0, 0, 0, 0, 0, 0, 10, 32, 1<<10, 0)
		cn2Bus := b2.cn("CAN_DataFrame.BusChannel", cn2ID, 0, 0, 0, 0, 0, 0, 8, 16, 1<<10, 0)
		cn2Struct := b2.cn("CAN_DataFrame", 0, cn2Bus, si2, 0, 0, 0, 10, 8, 16*8, 1<<10, 0)
		cn2Time := b2.cn("time", cn2Struct, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)
		cg2 := b2.block("##CG", []uint64{0, cn2Time, b2.text("CAN_DataFrame"), si2, 0, 0}, cgData)
		dg2 := b2.block("##DG", []uint64{0, cg2, outerDL, 0}, make([]byte, 8))
		nestedImg := b2.finish(dg2)
		if _, _, err := mf4.Load(bytes.NewReader(nestedImg), int64(len(nestedImg)), mf4.ReadOptions{}); !errors.Is(err, mf4.ErrInvalidFormat) {
			t.Fatalf("nested DL err = %v, want ErrInvalidFormat", err)
		}
	})
}

type mdfTestBuilder struct {
	buf bytes.Buffer
}

func newMDFTestBuilder(hdData []byte) *mdfTestBuilder {
	b := &mdfTestBuilder{}
	idBlock := make([]byte, 64)
	copy(idBlock[0:], "MDF     ")
	copy(idBlock[8:], "4.10    ")
	copy(idBlock[16:], "test    ")
	binary.LittleEndian.PutUint16(idBlock[28:], 410)
	b.buf.Write(idBlock)
	if hdData == nil {
		hdData = make([]byte, 32)
	}
	b.block("##HD", make([]uint64, 6), hdData)
	return b
}

func (b *mdfTestBuilder) block(id string, links []uint64, data []byte) uint64 {
	for b.buf.Len()%8 != 0 {
		b.buf.WriteByte(0)
	}
	addr := uint64(b.buf.Len())
	hdr := make([]byte, 24+len(links)*8)
	copy(hdr, id)
	binary.LittleEndian.PutUint64(hdr[8:], uint64(len(hdr)+len(data)))
	binary.LittleEndian.PutUint64(hdr[16:], uint64(len(links)))
	for i, l := range links {
		binary.LittleEndian.PutUint64(hdr[24+i*8:], l)
	}
	b.buf.Write(hdr)
	b.buf.Write(data)
	return addr
}

func (b *mdfTestBuilder) text(s string) uint64 {
	d := append([]byte(s), 0)
	for len(d)%8 != 0 {
		d = append(d, 0)
	}
	return b.block("##TX", nil, d)
}

func (b *mdfTestBuilder) cn(name string, next, comp, si, dataLink uint64, chType, syncType, dataType byte, byteOff, bitCount, flags, invBit uint32) uint64 {
	data := make([]byte, 72)
	data[0] = chType
	data[1] = syncType
	data[2] = dataType
	binary.LittleEndian.PutUint32(data[4:], byteOff)
	binary.LittleEndian.PutUint32(data[8:], bitCount)
	binary.LittleEndian.PutUint32(data[12:], flags)
	binary.LittleEndian.PutUint32(data[16:], invBit)
	return b.block("##CN", []uint64{next, comp, b.text(name), si, 0, dataLink, 0, 0}, data)
}

func (b *mdfTestBuilder) finish(firstDG uint64) []byte {
	img := b.buf.Bytes()
	binary.LittleEndian.PutUint64(img[64+24:], firstDG)
	return img
}

func buildSyntheticSiblingVLSDMF4(t *testing.T) []byte {
	t.Helper()
	// HD block with local-time flag (bit 0) and wall-clock 2026-06-01 12:00:00.
	hdData := make([]byte, 32)
	wall := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	binary.LittleEndian.PutUint64(hdData[0:], uint64(wall.UnixNano()))
	hdData[12] = 1 // local time flag, no tz offset
	b := newMDFTestBuilder(hdData)

	// Sibling VLSD CG (recordID=2, flags=1)
	vlsdCGData := make([]byte, 32)
	binary.LittleEndian.PutUint64(vlsdCGData[0:], 2)
	binary.LittleEndian.PutUint64(vlsdCGData[8:], 2)
	binary.LittleEndian.PutUint16(vlsdCGData[16:], 1) // VLSD flag
	vlsdCG := b.block("##CG", make([]uint64, 6), vlsdCGData)

	// Parent CAN_DataFrame CG (recordID=1):
	// sampleSize = 27 bytes + 1 invalidation byte = 28 bytes
	// Layout: time(0..8), Bus(8..10), ID(10..14), DLC(14), Dir_UTF8(15..19), DataBytes_VLSD_Off(19..27), invByte(27)
	si := b.block("##SI", []uint64{b.text("CAN1"), b.text("CAN1"), 0}, []byte{2, 2, 0, 0, 0, 0, 0, 0})
	// dataType=10 (byte array) on VLSD channel must still read offset as unsigned LE.
	cnData := b.cn("CAN_DataFrame.DataBytes", 0, 0, 0, vlsdCG, 1, 0, 10, 19, 64, (1<<10)|0x02, 0) // inv bit 0
	cnDir := b.cn("CAN_DataFrame.Dir", cnData, 0, 0, 0, 0, 0, 7, 15, 32, 1<<10, 0)                // UTF-8 text "Tx\x00\x00"
	cnDLC := b.cn("CAN_DataFrame.DLC", cnDir, 0, 0, 0, 0, 0, 0, 14, 8, 1<<10, 0)
	cnID := b.cn("CAN_DataFrame.ID", cnDLC, 0, 0, 0, 0, 0, 0, 10, 32, 1<<10, 0)
	cnBus := b.cn("CAN_DataFrame.BusChannel", cnID, 0, 0, 0, 0, 0, 0, 8, 16, 1<<10, 0)
	cnStruct := b.cn("CAN_DataFrame", 0, cnBus, si, 0, 0, 0, 10, 8, 19*8, 1<<10, 0)
	cnTime := b.cn("time", cnStruct, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)

	// Unsorted DG data stream (1-byte record ID):
	// VLSD rec 0 (id=2): len=4, DE AD BE EF (offset 0 in VLSD stream)
	// VLSD rec 1 (id=2): len=4, 11 22 33 44 (offset 8 in VLSD stream)
	// CAN rec 0 (id=1): t=0.01s, vlsdOff=0, inv=0 (valid)
	// CAN rec 1 (id=1): t=0.015s, vlsdOff=8, inv=0 (valid, nonzero VLSD offset)
	// CAN rec 2 (id=1): t=0.02s, vlsdOff=0, inv=1 (DataBytes invalid!)
	var dt bytes.Buffer
	dt.WriteByte(2)
	binary.Write(&dt, binary.LittleEndian, uint32(4))
	dt.Write([]byte{0xDE, 0xAD, 0xBE, 0xEF})
	dt.WriteByte(2)
	binary.Write(&dt, binary.LittleEndian, uint32(4))
	dt.Write([]byte{0x11, 0x22, 0x33, 0x44})

	writeCANRec := func(ts float64, vlsdOff uint64, inv byte) {
		rec := make([]byte, 28)
		binary.LittleEndian.PutUint64(rec[0:], math.Float64bits(ts))
		binary.LittleEndian.PutUint16(rec[8:], 1)
		binary.LittleEndian.PutUint32(rec[10:], 0x100)
		rec[14] = 4
		copy(rec[15:19], "Tx\x00\x00")
		binary.LittleEndian.PutUint64(rec[19:], vlsdOff)
		rec[27] = inv
		dt.WriteByte(1)
		dt.Write(rec)
	}
	// Emit 0.015s before 0.010s inside the same CG to verify per-CG chronological sorting.
	writeCANRec(0.015, 8, 0)
	writeCANRec(0.010, 0, 0)
	writeCANRec(0.020, 0, 1)

	dtAddr := b.block("##DT", nil, dt.Bytes())
	cg1Data := make([]byte, 32)
	binary.LittleEndian.PutUint64(cg1Data[0:], 1)
	binary.LittleEndian.PutUint64(cg1Data[8:], 2)
	binary.LittleEndian.PutUint16(cg1Data[16:], 0x06)
	binary.LittleEndian.PutUint16(cg1Data[18:], '.')
	binary.LittleEndian.PutUint32(cg1Data[24:], 27)
	binary.LittleEndian.PutUint32(cg1Data[28:], 1)
	cg1 := b.block("##CG", []uint64{vlsdCG, cnTime, b.text("CAN_DataFrame"), si, 0, 0}, cg1Data)
	dg := b.block("##DG", []uint64{0, cg1, dtAddr, 0}, []byte{1, 0, 0, 0, 0, 0, 0, 0})
	return b.finish(dg)
}

// buildSyntheticAdvancedMF4 constructs a minimal finalized MDF 4.10 image with:
//   - Zero HD start time (relative-only -> Unix epoch)
//   - DG1: Bus 1 fixed-array CAN_DataFrame compressed with DZ transposition (zipType=1)
//   - DG2: Bus 2 CAN_DataFrame with VLSD (channel_type=1) DataBytes pointing to ##SD
//   - DG3: Decoded non-bus-logging numeric channel group (must produce a diagnostic)
func buildSyntheticAdvancedMF4(t *testing.T) []byte {
	t.Helper()
	b := newMDFTestBuilder(nil)

	// --- DG3: Decoded non-bus-logging numeric group ---
	decSig := b.cn("EngineSpeed", 0, 0, 0, 0, 0, 0, 4, 8, 64, 0, 0)
	decTime := b.cn("time", decSig, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)
	cg3Data := make([]byte, 32)
	binary.LittleEndian.PutUint32(cg3Data[24:], 16)
	cg3 := b.block("##CG", []uint64{0, decTime, b.text("DecodedSignals"), 0, 0, 0}, cg3Data)
	dg3 := b.block("##DG", []uint64{0, cg3, 0, 0}, []byte{0, 0, 0, 0, 0, 0, 0, 0})

	// --- DG2: Bus 2 CAN FD with VLSD DataBytes in ##SD ---
	var sdPayload bytes.Buffer
	binary.Write(&sdPayload, binary.LittleEndian, uint32(12))
	for i := range 12 {
		sdPayload.WriteByte(byte(0xA0 + i))
	}
	sdAddr := b.block("##SD", nil, sdPayload.Bytes())
	// Record layout (25 bytes): time(0..8), Bus(8..10), ID(10..14), DLC(14), DataLength(15), EDL(16), DataBytes_VLSD_Offset(17..25)
	si2 := b.block("##SI", []uint64{b.text("CAN2"), b.text("CAN2"), 0}, []byte{2, 2, 0, 0, 0, 0, 0, 0})
	cn2Data := b.cn("CAN_DataFrame.DataBytes", 0, 0, 0, sdAddr, 1, 0, 0, 17, 64, 1<<10, 0)
	cn2EDL := b.cn("CAN_DataFrame.EDL", cn2Data, 0, 0, 0, 0, 0, 0, 16, 8, 1<<10, 0)
	cn2Len := b.cn("CAN_DataFrame.DataLength", cn2EDL, 0, 0, 0, 0, 0, 0, 15, 8, 1<<10, 0)
	cn2DLC := b.cn("CAN_DataFrame.DLC", cn2Len, 0, 0, 0, 0, 0, 0, 14, 8, 1<<10, 0)
	cn2ID := b.cn("CAN_DataFrame.ID", cn2DLC, 0, 0, 0, 0, 0, 0, 10, 32, 1<<10, 0)
	cn2Bus := b.cn("CAN_DataFrame.BusChannel", cn2ID, 0, 0, 0, 0, 0, 0, 8, 16, 1<<10, 0)
	cn2Struct := b.cn("CAN_DataFrame", 0, cn2Bus, si2, 0, 0, 0, 10, 8, 17*8, 1<<10, 0)
	cn2Time := b.cn("time", cn2Struct, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)
	rec2 := make([]byte, 25)
	binary.LittleEndian.PutUint64(rec2[0:], math.Float64bits(0.020))
	binary.LittleEndian.PutUint16(rec2[8:], 2)
	binary.LittleEndian.PutUint32(rec2[10:], 0x222)
	rec2[14] = 9                                // FD DLC 9 -> 12 bytes
	rec2[15] = 12                               // DataLength
	rec2[16] = 1                                // EDL
	binary.LittleEndian.PutUint64(rec2[17:], 0) // offset 0 in SD
	dt2 := b.block("##DT", nil, rec2)
	cg2Data := make([]byte, 32)
	binary.LittleEndian.PutUint64(cg2Data[8:], 1)
	binary.LittleEndian.PutUint16(cg2Data[16:], 0x06)
	binary.LittleEndian.PutUint16(cg2Data[18:], '.')
	binary.LittleEndian.PutUint32(cg2Data[24:], uint32(len(rec2)))
	cg2 := b.block("##CG", []uint64{0, cn2Time, b.text("CAN_DataFrame"), si2, 0, 0}, cg2Data)
	dg2 := b.block("##DG", []uint64{dg3, cg2, dt2, 0}, []byte{0, 0, 0, 0, 0, 0, 0, 0})

	// --- DG1: Bus 1 classical CAN with transposed DZ (rowSize = 23) ---
	// Record layout (23 bytes): time(0..8), Bus(8..10), ID(10..14), DLC(14), DataBytes(15..23)
	si1 := b.block("##SI", []uint64{b.text("CAN1"), b.text("CAN1"), 0}, []byte{2, 2, 0, 0, 0, 0, 0, 0})
	cn1Data := b.cn("CAN_DataFrame.DataBytes", 0, 0, 0, 0, 0, 0, 10, 15, 64, 1<<10, 0)
	cn1DLC := b.cn("CAN_DataFrame.DLC", cn1Data, 0, 0, 0, 0, 0, 0, 14, 8, 1<<10, 0)
	cn1ID := b.cn("CAN_DataFrame.ID", cn1DLC, 0, 0, 0, 0, 0, 0, 10, 32, 1<<10, 0)
	cn1Bus := b.cn("CAN_DataFrame.BusChannel", cn1ID, 0, 0, 0, 0, 0, 0, 8, 16, 1<<10, 0)
	cn1Struct := b.cn("CAN_DataFrame", 0, cn1Bus, si1, 0, 0, 0, 10, 8, 15*8, 1<<10, 0)
	cn1Time := b.cn("time", cn1Struct, 0, 0, 0, 2, 1, 4, 0, 64, 0, 0)

	const rowSize = 23
	rawRows := make([]byte, rowSize*2)
	// Row 0: t=0.010s, bus=1, id=0x111, dlc=2, [0x01, 0x02]
	binary.LittleEndian.PutUint64(rawRows[0:], math.Float64bits(0.010))
	binary.LittleEndian.PutUint16(rawRows[8:], 1)
	binary.LittleEndian.PutUint32(rawRows[10:], 0x111)
	rawRows[14] = 2
	rawRows[15] = 0x01
	rawRows[16] = 0x02
	// Row 1: t=0.030s, bus=1, id=0x111, dlc=2, [0x03, 0x04]
	binary.LittleEndian.PutUint64(rawRows[rowSize+0:], math.Float64bits(0.030))
	binary.LittleEndian.PutUint16(rawRows[rowSize+8:], 1)
	binary.LittleEndian.PutUint32(rawRows[rowSize+10:], 0x111)
	rawRows[rowSize+14] = 2
	rawRows[rowSize+15] = 0x03
	rawRows[rowSize+16] = 0x04

	// Transpose 2 x rowSize matrix column-major.
	transposed := make([]byte, len(rawRows))
	for col := range rowSize {
		transposed[col*2+0] = rawRows[0*rowSize+col]
		transposed[col*2+1] = rawRows[1*rowSize+col]
	}
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write(transposed)
	_ = zw.Close()

	dzData := make([]byte, 24+zbuf.Len())
	copy(dzData[0:2], "DT")
	dzData[2] = 1 // Deflate + transposition
	binary.LittleEndian.PutUint32(dzData[4:8], rowSize)
	binary.LittleEndian.PutUint64(dzData[8:16], uint64(len(transposed)))
	binary.LittleEndian.PutUint64(dzData[16:24], uint64(zbuf.Len()))
	copy(dzData[24:], zbuf.Bytes())
	dzAddr := b.block("##DZ", nil, dzData)

	cg1Data := make([]byte, 32)
	binary.LittleEndian.PutUint64(cg1Data[8:], 2)
	binary.LittleEndian.PutUint16(cg1Data[16:], 0x06)
	binary.LittleEndian.PutUint16(cg1Data[18:], '.')
	binary.LittleEndian.PutUint32(cg1Data[24:], rowSize)
	cg1 := b.block("##CG", []uint64{0, cn1Time, b.text("CAN_DataFrame"), si1, 0, 0}, cg1Data)
	dg1 := b.block("##DG", []uint64{dg2, cg1, dzAddr, 0}, []byte{0, 0, 0, 0, 0, 0, 0, 0})

	return b.finish(dg1)
}
