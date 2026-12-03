package dbc_test

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/dbc"
)

func TestSeriesNestedMultiplexingAndFormatFiltering(t *testing.T) {
	const rawDBC = `VERSION ""
NS_ :
BS_:
BU_: ECU

BO_ 291 Nested: 4 ECU
 SG_ Root M : 0|8@1+ (1,0) [0|255] "" ECU
 SG_ Child m2M : 8|8@1+ (2,100) [0|610] "" ECU
 SG_ Data m3 : 23|16@0- (1,-10) [-32778|32757] "" ECU

BO_ 512 ExplicitFD: 2 ECU
 SG_ Value : 0|16@1+ (1,0) [0|65535] "" ECU

BO_ 513 ImplicitClassic: 2 ECU
 SG_ Speed : 0|16@1+ (1,0) [0|65535] "" ECU

BO_ 514 PaddedFD: 9 ECU
 SG_ Val : 64|8@1+ (1,0) [0|255] "" ECU

SG_MUL_VAL_ 291 Child Root 2-2;
SG_MUL_VAL_ 291 Data Child 3-5,9-9;

BA_DEF_ BO_ "VFrameFormat" ENUM "StandardCAN","ExtendedCAN","reserved","J1939PG","reserved","reserved","reserved","reserved","reserved","reserved","reserved","reserved","reserved","reserved","StandardCAN_FD","ExtendedCAN_FD" ;
BA_ "VFrameFormat" BO_ 512 14 ;
BA_ "VFrameFormat" BO_ 514 14 ;
`
	db, err := dbc.Parse("nested.dbc", strings.NewReader(rawDBC))
	if err != nil {
		t.Fatalf("dbc.Parse: %v", err)
	}

	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	cap := gocan.NewCapture()
	add := func(ms int, id uint32, flags gocan.FrameFlags, data ...byte) {
		t.Helper()
		f, err := gocan.NewFrame(id, data, flags)
		if err != nil {
			t.Fatal(err)
		}
		if err := cap.Append(gocan.FrameEvent{
			Bus:       1,
			Timestamp: base.Add(time.Duration(ms) * time.Millisecond),
			Direction: gocan.DirectionReceive,
			Frame:     f,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Nested mux frames:
	// 1ms: Root=1 -> Child inactive, Data inactive
	// 2ms: Root=2, Child=3 (phys 106), Data=0x0064 (100 - 10 = 90) -> both active
	// 3ms: Root=2, Child=5 (phys 110), Data=0xff9c (-100 - 10 = -110) -> both active
	// 4ms: Root=2, Child=6 (phys 112) -> Child active, Data inactive (6 not in 3-5, 9)
	// 5ms: Root=2, Child=9 (phys 118), Data=0x0100 (256 - 10 = 246) -> both active
	add(1, 0x123, 0, 0x01, 0x03, 0x00, 0x64)
	add(2, 0x123, 0, 0x02, 0x03, 0x00, 0x64)
	add(3, 0x123, 0, 0x02, 0x05, 0xff, 0x9c)
	add(4, 0x123, 0, 0x02, 0x06, 0x00, 0x64)
	add(5, 0x123, 0, 0x02, 0x09, 0x01, 0x00)

	nestedMsg, _ := db.MessageByName("Nested")
	// Empty names decodes all signals in declaration order: Root, Child, Data.
	allSeries, _, err := nestedMsg.DecodeSeries(cap, gocan.Range{}, dbc.SeriesOptions{Bus: 1})
	if err != nil {
		t.Fatalf("DecodeSeries Nested: %v", err)
	}
	if len(allSeries) != 3 {
		t.Fatalf("series count = %d, want 3", len(allSeries))
	}
	wantChild := []float64{106, 110, 112, 118}
	if !slices.Equal(allSeries[1].Values, wantChild) {
		t.Fatalf("Child values = %v, want %v", allSeries[1].Values, wantChild)
	}
	wantData := []float64{90, -110, 246}
	if !slices.Equal(allSeries[2].Values, wantData) {
		t.Fatalf("Data values = %v, want %v", allSeries[2].Values, wantData)
	}

	// SignalDecoder.DecodePayload returns (0, false, nil) for inactive mux frame without error.
	dataDec, err := nestedMsg.SignalDecoder("Data")
	if err != nil {
		t.Fatal(err)
	}
	if _, active, err := dataDec.DecodePayload([]byte{0x02, 0x06, 0x00, 0x64}); err != nil || active {
		t.Fatalf("inactive DecodePayload = (active=%t, err=%v), want (false, nil)", active, err)
	}
	// Remote frame rejected by DecodeFrame.
	rem, _ := gocan.NewRemoteFrame(0x123, 4, false)
	if _, _, err := dataDec.DecodeFrame(rem); !errors.Is(err, dbc.ErrFrameMismatch) {
		t.Fatalf("remote DecodeFrame err = %v, want ErrFrameMismatch", err)
	}

	// ExplicitFD (0x200, VFrameFormat=StandardCAN_FD): classical 2-byte ignored, FD 2-byte decoded.
	add(10, 0x200, 0, 0x34, 0x12)
	add(20, 0x200, gocan.FrameFD, 0x78, 0x56)
	fdMsg, _ := db.MessageByName("ExplicitFD")
	fdSeries, _, err := fdMsg.DecodeSeries(cap, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Value")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fdSeries[0].Values, []float64{0x5678}) {
		t.Fatalf("ExplicitFD values = %v, want [22136]", fdSeries[0].Values)
	}

	// ImplicitClassic (0x201, length 2): classical 8-byte padded frame accepted,
	// classical 1-byte too short for 16-bit signal skipped, FD 8-byte (len != 2) skipped.
	add(30, 0x201, 0, 0x78, 0x56, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff)
	add(31, 0x201, 0, 0x10)
	add(32, 0x201, 0, 0x34, 0x12)
	add(33, 0x201, gocan.FrameFD, 0x9a, 0xbc, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff)
	impMsg, _ := db.MessageByName("ImplicitClassic")
	impSeries, _, err := impMsg.DecodeSeries(cap, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Speed")
	if err != nil {
		t.Fatal(err)
	}
	wantSpeed := []float64{0x5678, 0x1234}
	if len(impSeries[0].Values) != len(wantSpeed) {
		t.Fatalf("ImplicitClassic values = %v, want %v", impSeries[0].Values, wantSpeed)
	}
	for i := range wantSpeed {
		if math.Abs(impSeries[0].Values[i]-wantSpeed[i]) > 1e-9 {
			t.Fatalf("ImplicitClassic[%d] = %v, want %v", i, impSeries[0].Values[i], wantSpeed[i])
		}
	}

	// PaddedFD (9-byte FD definition encoded to legal 12-byte wire frame by Message.Encode).
	paddedMsg, _ := db.MessageByName("PaddedFD")
	encodedFD, err := paddedMsg.Encode(dbc.Values{"Val": 42})
	if err != nil {
		t.Fatalf("PaddedFD Encode: %v", err)
	}
	if encodedFD.DataLength() != 12 {
		t.Fatalf("encoded 9-byte FD wire length = %d, want 12", encodedFD.DataLength())
	}
	paddedDec, err := paddedMsg.SignalDecoder("Val")
	if err != nil {
		t.Fatal(err)
	}
	if v, active, err := paddedDec.DecodeFrame(encodedFD); err != nil || !active || v != 42 {
		t.Fatalf("PaddedFD DecodeFrame = (%v, %t, %v), want (42, true, nil)", v, active, err)
	}
	if err := cap.Append(gocan.FrameEvent{
		Bus: 1, Timestamp: base.Add(40 * time.Millisecond), Direction: gocan.DirectionReceive, Frame: encodedFD,
	}); err != nil {
		t.Fatal(err)
	}
	paddedSeries, _, err := paddedMsg.DecodeSeries(cap, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Val")
	if err != nil || !slices.Equal(paddedSeries[0].Values, []float64{42}) {
		t.Fatalf("PaddedFD DecodeSeries = (%+v, %v), want [42]", paddedSeries, err)
	}

	// J1939 defined via ProtocolType (without explicit VFrameFormat) must reject CAN FD frames,
	// and an incompatible CAN FD Tx frame must not trigger DirectionAuto ambiguity against a classical Rx frame.
	const j1939ProtoDBC = `VERSION ""
NS_ :
BS_:
BU_: ECU
BO_ 2364540158 EEC1: 8 ECU
 SG_ Speed : 0|8@1+ (1,0) [0|255] "" ECU
BA_DEF_ "ProtocolType" STRING ;
BA_ "ProtocolType" "J1939" ;
`
	jDB, err := dbc.Parse("j1939.dbc", strings.NewReader(j1939ProtoDBC))
	if err != nil {
		t.Fatal(err)
	}
	jMsg, _ := jDB.MessageByName("EEC1")
	jCap := gocan.NewCapture()
	fdJ, _ := gocan.NewFrame(0x0CF00400, []byte{42, 0, 0, 0, 0, 0, 0, 0}, gocan.FrameExtended|gocan.FrameFD)
	clJ, _ := gocan.NewFrame(0x0CF00400, []byte{99, 0, 0, 0, 0, 0, 0, 0}, gocan.FrameExtended)
	_ = jCap.Append(gocan.FrameEvent{Bus: 1, Timestamp: base, Direction: gocan.DirectionTransmit, Frame: fdJ})
	_ = jCap.Append(gocan.FrameEvent{Bus: 1, Timestamp: base.Add(time.Millisecond), Direction: gocan.DirectionReceive, Frame: clJ})
	jSeries, jCur, err := jMsg.DecodeSeries(jCap, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "Speed")
	if err != nil || !slices.Equal(jSeries[0].Values, []float64{99}) {
		t.Fatalf("J1939 ProtocolType DecodeSeries = (%+v, %v), want [99] (incompatible FD Tx ignored)", jSeries, err)
	}
	// Incremental Since(jCur) with another source address on same PGN + ErrAmbiguousDirection keeps r.Start().
	clJ2, _ := gocan.NewFrame(0x0CF00401, []byte{100, 0, 0, 0, 0, 0, 0, 0}, gocan.FrameExtended)
	_ = jCap.Append(gocan.FrameEvent{Bus: 1, Timestamp: base.Add(2 * time.Millisecond), Direction: gocan.DirectionReceive, Frame: clJ2})
	jInc, jCur2, err := jMsg.DecodeSeries(jCap, gocan.Since(jCur), dbc.SeriesOptions{Bus: 1}, "Speed")
	if err != nil || !slices.Equal(jInc[0].Values, []float64{100}) {
		t.Fatalf("J1939 incremental DecodeSeries = (%+v, %v), want [100]", jInc, err)
	}
	_ = jCap.Append(gocan.FrameEvent{Bus: 1, Timestamp: base.Add(3 * time.Millisecond), Direction: gocan.DirectionTransmit, Frame: clJ})
	if _, retCur, err := jMsg.DecodeSeries(jCap, gocan.Since(jCur2), dbc.SeriesOptions{Bus: 1}, "Speed"); !errors.Is(err, dbc.ErrAmbiguousDirection) || retCur != jCur2 {
		t.Fatalf("J1939 ambiguous Since(cur) = (cur=%+v, err=%v), want (cur=%+v, ErrAmbiguousDirection)", retCur, err, jCur2)
	}

	// Empty-capture DirectionAuto under concurrent first append must never advance next past an undecoded frame.
	for _, isJ1939 := range []bool{false, true} {
		for range 200 {
			liveCap := gocan.NewCapture()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if isJ1939 {
					_ = liveCap.Append(gocan.FrameEvent{Bus: 1, Timestamp: base, Direction: gocan.DirectionReceive, Frame: clJ})
				} else {
					_ = liveCap.Append(gocan.FrameEvent{Bus: 1, Timestamp: base, Direction: gocan.DirectionReceive, Frame: encodedFD})
				}
			}()
			targetMsg, sigName := paddedMsg, "Val"
			if isJ1939 {
				targetMsg, sigName = jMsg, "Speed"
			}
			s1, c1, err := targetMsg.DecodeSeries(liveCap, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, sigName)
			if err != nil {
				t.Fatalf("live initial DecodeSeries: %v", err)
			}
			<-done
			s2, _, err := targetMsg.DecodeSeries(liveCap, gocan.Since(c1), dbc.SeriesOptions{Bus: 1}, sigName)
			if err != nil {
				t.Fatalf("live follow-up DecodeSeries: %v", err)
			}
			if total := len(s1[0].Values) + len(s2[0].Values); total != 1 {
				t.Fatalf("isJ1939=%t: initial(%d) + followup(%d) = %d samples, want 1", isJ1939, len(s1[0].Values), len(s2[0].Values), total)
			}
		}
	}
}

func BenchmarkSignalDecoderPayload(b *testing.B) {
	const rawDBC = `VERSION ""
NS_ :
BS_:
BU_: ECU
BO_ 256 Pack: 8 ECU
 SG_ Mode M : 0|8@1+ (1,0) [0|255] "" ECU
 SG_ CellA m0 : 16|16@1+ (0.1,-10) [-10|6543.5] "V" ECU
`
	db, err := dbc.Parse("bench.dbc", strings.NewReader(rawDBC))
	if err != nil {
		b.Fatal(err)
	}
	msg, _ := db.MessageByName("Pack")
	dec, err := msg.SignalDecoder("CellA")
	if err != nil {
		b.Fatal(err)
	}
	activePayload := []byte{0x00, 0x00, 0xC8, 0x00, 0, 0, 0, 0}
	inactivePayload := []byte{0x01, 0x00, 0xC8, 0x00, 0, 0, 0, 0}

	b.Run("active", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v, ok, err := dec.DecodePayload(activePayload)
			if err != nil || !ok || math.Abs(v-10.0) > 1e-9 {
				b.Fatalf("unexpected (%v, %t, %v)", v, ok, err)
			}
		}
	})
	b.Run("inactive", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, ok, err := dec.DecodePayload(inactivePayload)
			if err != nil || ok {
				b.Fatalf("unexpected (%t, %v)", ok, err)
			}
		}
	})
}
