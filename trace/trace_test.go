package trace_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/asc"
	"github.com/tomrford/gocan/dbc"
	"github.com/tomrford/gocan/mf4"
	"github.com/tomrford/gocan/trace"
)

const testDBC = `VERSION ""

NS_ :

BS_:

BU_: ECU BMS BOOST

BO_ 256 PackStatus: 4 BMS
 SG_ Mode M : 0|8@1+ (1,0) [0|255] "" ECU
 SG_ State : 8|8@1+ (1,0) [0|255] "" ECU
 SG_ CellA m0 : 16|16@1+ (0.1,-10) [-10|6543.5] "V" ECU
 SG_ CellB m1 : 16|16@1- (0.5,0) [-16384|16383.5] "A" ECU

BO_ 512 ControlCmd: 2 BOOST
 SG_ Target : 0|16@1+ (1,0) [0|65535] "rpm" ECU

BO_ 768 SharedDiag: 2 ECU
 SG_ Counter : 0|16@1+ (1,0) [0|65535] "" ECU

BO_ 2364540158 EEC1: 8 ECU
 SG_ EngineSpeed : 24|16@1+ (0.125,0) [0|8031.875] "rpm" ECU

BO_ 2566834942 LongJ1939: 16 ECU
 SG_ Value : 0|8@1+ (1,0) [0|255] "" ECU

VAL_ 256 State 0 "Off" 1 "Precharge" 2 "Active" 2 "Running" ;

BA_DEF_ "ProtocolType" STRING ;
BA_DEF_ BO_ "VFrameFormat" ENUM "StandardCAN","ExtendedCAN","reserved","J1939PG","reserved","reserved","reserved","reserved","reserved","reserved","reserved","reserved","reserved","reserved","StandardCAN_FD","ExtendedCAN_FD" ;
BA_ "VFrameFormat" BO_ 2364540158 3 ;
BA_ "VFrameFormat" BO_ 2566834942 3 ;
`

func TestTraceImportAndDBCSeriesEndToEnd(t *testing.T) {
	originalLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = originalLocal })

	db, err := dbc.Parse("bench.dbc", strings.NewReader(testDBC))
	if err != nil {
		t.Fatalf("dbc.Parse: %v", err)
	}

	start := time.Date(2026, time.October, 5, 14, 0, 0, 0, time.UTC)
	src := gocan.NewCapture()
	appendFrame := func(bus gocan.BusID, off time.Duration, dir gocan.Direction, id uint32, flags gocan.FrameFlags, data []byte) {
		t.Helper()
		f, err := gocan.NewFrame(id, data, flags)
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Append(gocan.FrameEvent{
			Bus:       bus,
			Timestamp: start.Add(off),
			Direction: dir,
			Frame:     f,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// PackStatus (0x100, Rx), ControlCmd (0x200, Tx-only), SharedDiag (0x300, Tx+Rx),
	// and J1939 EEC1 (PGN 0xF004, two SAs) appended in chronological order.
	p0 := make([]byte, 4)
	p0[0] = 0
	p0[1] = 1
	binary.LittleEndian.PutUint16(p0[2:], 200)
	appendFrame(1, 0, gocan.DirectionReceive, 0x100, 0, p0)

	// ControlCmd (0x200, Tx-only, simulating BOOST control transmission).
	appendFrame(1, 5*time.Millisecond, gocan.DirectionTransmit, 0x200, 0, []byte{0xE8, 0x03}) // 1000 rpm

	p1 := make([]byte, 4)
	p1[0] = 1
	p1[1] = 2
	neg := int16(-20)
	binary.LittleEndian.PutUint16(p1[2:], uint16(neg))
	appendFrame(1, 10*time.Millisecond, gocan.DirectionReceive, 0x100, 0, p1)

	// SharedDiag (0x300, both Rx and Tx -> zero Direction merges both; explicit Rx/Tx filter).
	appendFrame(1, 12*time.Millisecond, gocan.DirectionTransmit, 0x300, 0, []byte{1, 0})
	appendFrame(1, 15*time.Millisecond, gocan.DirectionReceive, 0x300, 0, []byte{2, 0})

	p2 := make([]byte, 4)
	p2[0] = 0
	p2[1] = 2
	binary.LittleEndian.PutUint16(p2[2:], 350)
	appendFrame(1, 20*time.Millisecond, gocan.DirectionReceive, 0x100, 0, p2)

	// Short classical frame (2 bytes): State (byte 1) still decodes, CellA/CellB omitted.
	appendFrame(1, 25*time.Millisecond, gocan.DirectionReceive, 0x100, 0, []byte{0, 0})

	// J1939 EEC1 (PGN 0xF004) from two different source addresses (0x00 and 0x01).
	j1 := make([]byte, 8)
	binary.LittleEndian.PutUint16(j1[3:], 8000) // 1000.0 rpm
	appendFrame(1, 30*time.Millisecond, gocan.DirectionReceive, 0x0CF00400, gocan.FrameExtended, j1)
	j2 := make([]byte, 8)
	binary.LittleEndian.PutUint16(j2[3:], 16000) // 2000.0 rpm
	appendFrame(1, 40*time.Millisecond, gocan.DirectionReceive, 0x0CF00401, gocan.FrameExtended, j2)

	// Export to both MF4 (compressed, with embedded DBC) and ASC on disk.
	dir := t.TempDir()
	mf4Path := filepath.Join(dir, "session.mf4")
	mf4File, err := os.Create(mf4Path)
	if err != nil {
		t.Fatal(err)
	}
	mw, err := mf4.NewWriter(mf4File, mf4.Config{
		Compression: true,
		BusNames:    map[gocan.BusID]string{1: "VehicleCAN"},
		Databases:   []mf4.Database{{Bus: 1, Name: "bench.dbc", Data: db.Source()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.WriteRecords(gocan.Range{}, mw); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mf4File.Close(); err != nil {
		t.Fatal(err)
	}

	ascPath := filepath.Join(dir, "session.asc")
	var ascBuf bytes.Buffer
	aw := asc.NewWriter(&ascBuf)
	if _, err := src.WriteRecords(gocan.Range{}, aw); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ascPath, ascBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reload both via trace.LoadFile and via non-ReaderAt streaming trace.Load
	// (with neutral filename to verify magic/content detection).
	mf4Bytes, err := os.ReadFile(mf4Path)
	if err != nil {
		t.Fatal(err)
	}

	type loadedCase struct {
		name      string
		capture   *gocan.Capture
		meta      trace.Metadata
		wantFmt   trace.Format
		expectDBC bool
	}
	c1, m1, err := trace.LoadFile(mf4Path, trace.Options{})
	if err != nil {
		t.Fatalf("LoadFile mf4: %v", err)
	}
	// Wrap in io.NopCloser(bytes.NewBuffer) to strip ReaderAt/Size and test streaming path.
	c2, m2, err := trace.Load(io.NopCloser(bytes.NewBuffer(mf4Bytes)), "upload.bin", trace.Options{})
	if err != nil {
		t.Fatalf("Load stream mf4: %v", err)
	}
	c3, m3, err := trace.LoadFile(ascPath, trace.Options{Location: time.UTC})
	if err != nil {
		t.Fatalf("LoadFile asc: %v", err)
	}
	c4, m4, err := trace.Load(io.NopCloser(bytes.NewBuffer(ascBuf.Bytes())), "upload.bin", trace.Options{Location: time.UTC})
	if err != nil {
		t.Fatalf("Load stream asc: %v", err)
	}

	cases := []loadedCase{
		{"mf4_file", c1, m1, trace.FormatMF4, true},
		{"mf4_stream", c2, m2, trace.FormatMF4, true},
		{"asc_file", c3, m3, trace.FormatASC, false},
		{"asc_stream", c4, m4, trace.FormatASC, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.meta.Format != tc.wantFmt {
				t.Fatalf("Format = %v, want %v", tc.meta.Format, tc.wantFmt)
			}
			activeDB := db
			if tc.expectDBC {
				if len(tc.meta.Databases) != 1 || tc.meta.Databases[0].Bus != 1 {
					t.Fatalf("expected 1 embedded DBC on bus 1, got %+v", tc.meta.Databases)
				}
				parsed, err := dbc.Parse(tc.meta.Databases[0].Name, bytes.NewReader(tc.meta.Databases[0].Data))
				if err != nil {
					t.Fatalf("parse embedded DBC: %v", err)
				}
				activeDB = parsed
			}

			// 1. Multi-signal decode of PackStatus (enum State + muxed CellA & CellB).
			packMsg, _ := activeDB.MessageByName("PackStatus")
			series, cursor, err := packMsg.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "State", "CellA", "CellB")
			if err != nil {
				t.Fatalf("DecodeSeries PackStatus: %v", err)
			}
			// State: all 4 frames (including short 2-byte frame) -> numeric [1, 2, 2, 0] (not strings!).
			assertSeries(t, series[0], "State",
				[]int64{start.UnixNano(), start.Add(10 * time.Millisecond).UnixNano(), start.Add(20 * time.Millisecond).UnixNano(), start.Add(25 * time.Millisecond).UnixNano()},
				[]float64{1, 2, 2, 0},
			)
			// CellA (m0): dense 2 samples only (no NaNs for m1 or short frame!).
			assertSeries(t, series[1], "CellA",
				[]int64{start.UnixNano(), start.Add(20 * time.Millisecond).UnixNano()},
				[]float64{10.0, 25.0},
			)
			// CellB (m1): dense 1 signed sample (-10.0).
			assertSeries(t, series[2], "CellB",
				[]int64{start.Add(10 * time.Millisecond).UnixNano()},
				[]float64{-10.0},
			)

			// Verify SignalDecoder numeric + VAL_ label lookup. Raw 2 is
			// described twice; Label names it as Decode does, by the first.
			stateDec, err := packMsg.SignalDecoder("State")
			if err != nil {
				t.Fatal(err)
			}
			if lbl, ok := stateDec.Label(2); !ok || lbl != "Active" {
				t.Fatalf("Label(2) = (%q, %t), want (Active, true)", lbl, ok)
			}
			if decoded, err := packMsg.DecodePayload([]byte{1, 2}, "State"); err != nil || decoded != "Active" {
				t.Fatalf("DecodePayload State raw 2 = (%v, %v), want (Active, nil)", decoded, err)
			}

			// 2. Tx-only ControlCmd decoded cleanly with zero Direction.
			ctrlMsg, _ := activeDB.MessageByName("ControlCmd")
			ctrlSeries, _, err := ctrlMsg.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Target")
			if err != nil {
				t.Fatalf("DecodeSeries ControlCmd: %v", err)
			}
			assertSeries(t, ctrlSeries[0], "Target",
				[]int64{start.Add(5 * time.Millisecond).UnixNano()},
				[]float64{1000},
			)

			// 3. SharedDiag (both Rx and Tx): zero Direction merges both; explicit Rx/Tx filter.
			diagMsg, _ := activeDB.MessageByName("SharedDiag")
			bothDiag, _, err := diagMsg.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Counter")
			if err != nil {
				t.Fatal(err)
			}
			assertSeries(t, bothDiag[0], "Counter",
				[]int64{start.Add(12 * time.Millisecond).UnixNano(), start.Add(15 * time.Millisecond).UnixNano()},
				[]float64{1, 2},
			)
			rxDiag, _, err := diagMsg.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1, Direction: gocan.DirectionReceive}, "Counter")
			if err != nil {
				t.Fatal(err)
			}
			assertSeries(t, rxDiag[0], "Counter", []int64{start.Add(15 * time.Millisecond).UnixNano()}, []float64{2})
			txDiag, _, err := diagMsg.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1, Direction: gocan.DirectionTransmit}, "Counter")
			if err != nil {
				t.Fatal(err)
			}
			assertSeries(t, txDiag[0], "Counter", []int64{start.Add(12 * time.Millisecond).UnixNano()}, []float64{1})

			// 4. J1939 PGN across two source addresses + >8B TP rejection.
			eec1, _ := activeDB.MessageByName("EEC1")
			jSeries, _, err := eec1.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "EngineSpeed")
			if err != nil {
				t.Fatalf("DecodeSeries EEC1: %v", err)
			}
			assertSeries(t, jSeries[0], "EngineSpeed",
				[]int64{start.Add(30 * time.Millisecond).UnixNano(), start.Add(40 * time.Millisecond).UnixNano()},
				[]float64{1000, 2000},
			)
			longJ, _ := activeDB.MessageByName("LongJ1939")
			if _, _, err := longJ.DecodeSeries(tc.capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Value"); !errors.Is(err, dbc.ErrUnsupportedMessage) {
				t.Fatalf("LongJ1939 err = %v, want ErrUnsupportedMessage", err)
			}

			// 5. Incremental live tailing with Since(cursor).
			p3 := make([]byte, 4)
			p3[0] = 0
			p3[1] = 2
			binary.LittleEndian.PutUint16(p3[2:], 500) // 40.0V
			fNew, _ := gocan.NewFrame(0x100, p3, 0)
			if err := tc.capture.Append(gocan.FrameEvent{
				Bus:       1,
				Timestamp: start.Add(50 * time.Millisecond),
				Direction: gocan.DirectionReceive,
				Frame:     fNew,
			}); err != nil {
				t.Fatal(err)
			}
			tail, _, err := packMsg.DecodeSeries(tc.capture, gocan.Since(cursor), dbc.SeriesOptions{Bus: 1, Direction: gocan.DirectionReceive}, "CellA")
			if err != nil {
				t.Fatalf("DecodeSeries incremental tail: %v", err)
			}
			assertSeries(t, tail[0], "CellA",
				[]int64{start.Add(50 * time.Millisecond).UnixNano()},
				[]float64{40.0},
			)
		})
	}
}

func TestTraceLimitsAndUnsupportedFormat(t *testing.T) {
	if got := trace.Detect("misnamed.mf4", []byte("date Tue Apr 28 10:00:00 2026\n")); got != trace.FormatASC {
		t.Fatalf("Detect ASC header with .mf4 extension = %v, want FormatASC", got)
	}
	if _, _, err := trace.Load(strings.NewReader("not a trace"), "mystery.xyz", trace.Options{}); !errors.Is(err, trace.ErrUnsupportedFormat) {
		t.Fatalf("unsupported format err = %v, want ErrUnsupportedFormat", err)
	}
	ascData := "base hex timestamps absolute\n0.001 1 100 Rx d 1 aa\n0.002 1 100 Rx d 1 bb\n"
	if _, _, err := trace.Load(strings.NewReader(ascData), "t.asc", trace.Options{
		Limits: trace.Limits{MaxInputBytes: 20},
	}); !errors.Is(err, trace.ErrLimitExceeded) {
		t.Fatalf("MaxInputBytes err = %v, want ErrLimitExceeded", err)
	}
	if _, _, err := trace.Load(strings.NewReader(ascData), "t.asc", trace.Options{
		Limits: trace.Limits{MaxRecords: 1},
	}); !errors.Is(err, trace.ErrLimitExceeded) {
		t.Fatalf("MaxRecords err = %v, want ErrLimitExceeded", err)
	}

	// Positioned seekable reader must start from its current offset, not byte 0.
	prefixed := "JUNKPREFIXbase hex timestamps absolute\n0.001 1 100 Rx d 1 aa\n"
	sr := strings.NewReader(prefixed)
	if _, err := sr.Seek(int64(len("JUNKPREFIX")), io.SeekStart); err != nil {
		t.Fatal(err)
	}
	cPos, _, err := trace.Load(sr, "positioned.asc", trace.Options{})
	if err != nil || cPos.Len() != 1 {
		t.Fatalf("positioned strings.Reader Load = (len=%d, err=%v), want (1, nil)", cPos.Len(), err)
	}

	// Streaming MaxInputBytes=1 must reject before reading past the limit.
	var readCount int
	counting := &countingReader{r: strings.NewReader(ascData), n: &readCount}
	if _, _, err := trace.Load(counting, "t.asc", trace.Options{
		Limits: trace.Limits{MaxInputBytes: 1},
	}); !errors.Is(err, trace.ErrLimitExceeded) {
		t.Fatalf("streaming MaxInputBytes=1 err = %v, want ErrLimitExceeded", err)
	}
	if readCount > 2 {
		t.Fatalf("MaxInputBytes=1 consumed %d bytes, want <= 2", readCount)
	}

	// MaxInputBytes=math.MaxInt64 must not overflow on MF4 streaming path.
	var mf4Buf bytes.Buffer
	tmpPath := filepath.Join(t.TempDir(), "maxint.mf4")
	f, err := os.Create(tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	mw, err := mf4.NewWriter(f, mf4.Config{})
	if err != nil {
		t.Fatal(err)
	}
	fr, _ := gocan.NewFrame(0x100, []byte{0x42}, 0)
	if err := mw.WriteFrame(gocan.FrameEvent{Bus: 1, Timestamp: time.Unix(1, 0).UTC(), Direction: gocan.DirectionReceive, Frame: fr}); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	rawMF4, err := os.ReadFile(tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	mf4Buf.Write(rawMF4)
	cMax, _, err := trace.Load(io.NopCloser(&mf4Buf), "upload.bin", trace.Options{
		Limits: trace.Limits{MaxInputBytes: math.MaxInt64},
	})
	if err != nil || cMax.Len() != 1 {
		t.Fatalf("MF4 streaming MaxInt64 = (len=%d, err=%v), want (1, nil)", cMax.Len(), err)
	}

	// Exact-limit probe and buffered sniff errors must propagate without blocking on extra reads.
	sentinelErr := errors.New("boom I/O error")
	errReader := &afterBytesErrReader{data: []byte("abcd"), err: sentinelErr}
	if _, _, err := trace.Load(errReader, "unknown.bin", trace.Options{
		Limits: trace.Limits{MaxInputBytes: 4},
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("exact-limit probe err = %v, want %v", err, sentinelErr)
	}
	sameReadErr := &sameReadErrReader{data: bytes.Repeat([]byte("x"), 65), err: sentinelErr}
	if _, _, err := trace.Load(sameReadErr, "unknown.bin", trace.Options{}); !errors.Is(err, sentinelErr) {
		t.Fatalf("same-read 65B+err = %v, want %v", err, sentinelErr)
	}
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	go func() { _, _ = pw.Write(bytes.Repeat([]byte("x"), 64)) }()
	if _, _, err := trace.Load(pr, "unknown.bin", trace.Options{}); !errors.Is(err, trace.ErrUnsupportedFormat) {
		t.Fatalf("open 64B pipe err = %v, want ErrUnsupportedFormat", err)
	}

	// Out-of-order ASC loaded via trace.Load must yield strictly monotonic DecodeSeries Times.
	oooASC := strings.Join([]string{
		"date Tue Apr 28 10:00:00.000 2026",
		"base hex timestamps absolute",
		"Begin Triggerblock Tue Apr 28 10:00:00.000 2026",
		"0.000000 1 100 Rx d 4 00 00 c8 00",
		"0.020000 1 100 Rx d 4 00 02 5e 01",
		"0.010000 1 100 Rx d 4 00 01 2c 01",
		"End TriggerBlock",
	}, "\n")
	oooCap, oooMeta, err := trace.Load(strings.NewReader(oooASC), "merged.asc", trace.Options{Location: time.UTC})
	if err != nil {
		t.Fatalf("trace.Load out-of-order ASC: %v", err)
	}
	db, err := dbc.Parse("bench.dbc", strings.NewReader(testDBC))
	if err != nil {
		t.Fatal(err)
	}
	packMsg, _ := db.MessageByName("PackStatus")
	oooSeries, _, err := packMsg.DecodeSeries(oooCap, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "State", "CellA")
	if err != nil {
		t.Fatalf("DecodeSeries out-of-order ASC: %v", err)
	}
	t0 := oooMeta.StartTime
	assertSeries(t, oooSeries[0], "State",
		[]int64{t0.UnixNano(), t0.Add(10 * time.Millisecond).UnixNano(), t0.Add(20 * time.Millisecond).UnixNano()},
		[]float64{0, 1, 2},
	)
	assertSeries(t, oooSeries[1], "CellA",
		[]int64{t0.UnixNano(), t0.Add(10 * time.Millisecond).UnixNano(), t0.Add(20 * time.Millisecond).UnixNano()},
		[]float64{10.0, 20.0, 25.0},
	)
}

type afterBytesErrReader struct {
	data []byte
	err  error
}

func (r *afterBytesErrReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

type sameReadErrReader struct {
	data []byte
	err  error
}

func (r *sameReadErrReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, r.err
}

type countingReader struct {
	r io.Reader
	n *int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += n
	return n, err
}

func assertSeries(t *testing.T, got dbc.SignalSeries, wantName string, wantTimes []int64, wantValues []float64) {
	t.Helper()
	if got.Name != wantName {
		t.Fatalf("series name = %q, want %q", got.Name, wantName)
	}
	if !slices.Equal(got.Times, wantTimes) {
		t.Fatalf("signal %q times = %v, want %v", wantName, got.Times, wantTimes)
	}
	if len(got.Values) != len(wantValues) {
		t.Fatalf("signal %q values len = %d, want %d (%v)", wantName, len(got.Values), len(wantValues), got.Values)
	}
	for i := range wantValues {
		if math.Abs(got.Values[i]-wantValues[i]) > 1e-9 {
			t.Fatalf("signal %q value[%d] = %v, want %v", wantName, i, got.Values[i], wantValues[i])
		}
	}
}
