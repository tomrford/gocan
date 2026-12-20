package asc_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/asc"
)

func TestWriterReaderRoundTrip(t *testing.T) {
	originalLocal := time.Local
	time.Local = time.FixedZone("TEST", -4*3600)
	t.Cleanup(func() { time.Local = originalLocal })

	// ASC header date has millisecond resolution; offsets have microsecond
	// resolution. A start between milliseconds must still read back exactly.
	start := time.Date(2026, time.August, 1, 12, 34, 56, 789_400_000, time.UTC)
	headerStart := start.Truncate(time.Millisecond)
	src := gocan.NewCapture()

	classic, err := gocan.NewFrame(0x123, []byte{0xaa, 0xbb}, 0)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := gocan.NewRemoteFrame(0x321, 8, false)
	if err != nil {
		t.Fatal(err)
	}
	extRemote, err := gocan.NewRemoteFrame(0x18F00400, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	fdPayload := make([]byte, 12)
	for i := range fdPayload {
		fdPayload[i] = byte(i + 1)
	}
	fd, err := gocan.NewFrame(
		0x1abcde,
		fdPayload,
		gocan.FrameExtended|gocan.FrameFD|gocan.FrameBitRateSwitch|gocan.FrameErrorStateIndicator,
	)
	if err != nil {
		t.Fatal(err)
	}

	wantFrames := []gocan.FrameEvent{
		{Bus: 1, Timestamp: start, Direction: gocan.DirectionReceive, Frame: classic},
		{Bus: 1, Timestamp: start.Add(2500 * time.Microsecond), Direction: gocan.DirectionTransmit, Frame: remote},
		{Bus: 2, Timestamp: start.Add(3 * time.Millisecond), Direction: gocan.DirectionTransmit, Frame: fd},
		{Bus: 2, Timestamp: start.Add(4 * time.Millisecond), Direction: gocan.DirectionReceive, Frame: extRemote},
	}
	state1, err := gocan.NewControllerStateEvent(1, start.Add(1*time.Millisecond), gocan.ControllerPassive, 132, 12, true)
	if err != nil {
		t.Fatal(err)
	}
	state2, err := gocan.NewControllerStateEvent(2, start.Add(3500*time.Microsecond), gocan.ControllerBusOff, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	errEv, err := gocan.NewErrorFrameEvent(2, start.Add(5*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	overrunEv, err := gocan.NewReceiveOverrunEvent(1, start.Add(6*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	wantEvents := []gocan.Event{state1, state2, errEv, overrunEv}

	// Interleave in chronological order.
	mustAppend := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mustAppend(src.Append(wantFrames[0]))
	mustAppend(src.AppendEvent(wantEvents[0]))
	mustAppend(src.Append(wantFrames[1]))
	mustAppend(src.Append(wantFrames[2]))
	mustAppend(src.AppendEvent(wantEvents[1]))
	mustAppend(src.Append(wantFrames[3]))
	mustAppend(src.AppendEvent(wantEvents[2]))
	mustAppend(src.AppendEvent(wantEvents[3]))

	var buf bytes.Buffer
	w := asc.NewWriter(&buf)
	if _, err := src.WriteRecords(gocan.Range{}, w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	gotCap, meta, err := asc.Load(bytes.NewReader(buf.Bytes()), asc.ReadOptions{})
	if err != nil {
		t.Fatalf("asc.Load: %v", err)
	}
	if !meta.HasStartTime || !meta.StartTime.Equal(headerStart) {
		t.Fatalf("StartTime = (%v, %t), want (%v, true)", meta.StartTime, meta.HasStartTime, headerStart)
	}
	if !slices.Equal(meta.Buses, []gocan.BusID{1, 2}) {
		t.Fatalf("Buses = %v, want [1 2]", meta.Buses)
	}
	if len(meta.Diagnostics) != 0 || meta.DroppedDiagnostics != 0 {
		t.Fatalf("unexpected diagnostics: %+v (dropped=%d)", meta.Diagnostics, meta.DroppedDiagnostics)
	}

	fSeq, _, err := gotCap.Frames(gocan.Range{})
	if err != nil {
		t.Fatal(err)
	}
	gotFrames := slices.Collect(fSeq)
	if !slices.Equal(gotFrames, wantFrames) {
		t.Fatalf("frames mismatch:\n got: %+v\nwant: %+v", gotFrames, wantFrames)
	}

	eSeq, _, err := gotCap.Events(gocan.Range{})
	if err != nil {
		t.Fatal(err)
	}
	gotEvents := slices.Collect(eSeq)
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("events mismatch:\n got: %+v\nwant: %+v", gotEvents, wantEvents)
	}
}

func TestReaderRealWorldCompatibilityAndDiagnostics(t *testing.T) {
	t.Run("relative_timestamps_malformed_lines_and_headers", func(t *testing.T) {
		// Malformed non-UTF-8 date followed by 12-hour PM date, then unreadable
		// Triggerblock that must not overwrite the valid date; relative timestamps
		// accumulating across both an unknown statistic line and a skipped malformed line.
		input := strings.Join([]string{
			"date invalid \xff",
			"date Tue Apr 28 03:13:58.123 pm 2026",
			"base hex timestamps relative",
			"// version \xff",
			"Begin Triggerblock sometime",
			"0.100000 1 123 Rx d 1 aa",
			"0.200000 1 123 Rx d 2 bb", // truncated payload -> skipped, delta still counts
			"0.050000 CANFD_STATISTIC ignored",
			"0.150000 CANFD 1 TxRq 320 1 0 f 64 " + strings.Repeat("ab ", 64) + "0 0 0",
			"0.050000 CANFD 1 Rx 18fee900x - 1 0 9 8 01 02 03 04 05 06 07 08", // DLC 9 != len 8 -> skipped
			"0.050000 0 123 Rx d 1 cc", // channel 0 -> bus 1 with diagnostic
			"End TriggerBlock",
		}, "\n")

		cap, meta, err := asc.Load(strings.NewReader(input), asc.ReadOptions{Location: time.UTC})
		if err != nil {
			t.Fatalf("asc.Load: %v", err)
		}
		wantStart := time.Date(2026, time.April, 28, 15, 13, 58, 123_000_000, time.UTC)
		if !meta.HasStartTime || !meta.StartTime.Equal(wantStart) {
			t.Fatalf("StartTime = (%v, %t), want (%v, true)", meta.StartTime, meta.HasStartTime, wantStart)
		}
		fSeq, _, err := cap.Frames(gocan.Range{})
		if err != nil {
			t.Fatal(err)
		}
		frames := slices.Collect(fSeq)
		if len(frames) != 3 {
			t.Fatalf("frames len = %d, want 3 (diagnostics: %+v)", len(frames), meta.Diagnostics)
		}
		// Cumulative relative offsets: 0.1s, 0.1+0.2+0.05+0.15=0.5s, 0.5+0.05+0.05=0.6s.
		wantOffsets := []time.Duration{
			100 * time.Millisecond,
			500 * time.Millisecond,
			600 * time.Millisecond,
		}
		for i, wantOff := range wantOffsets {
			gotOff := frames[i].Timestamp.Sub(wantStart)
			if gotOff != wantOff {
				t.Fatalf("frame[%d] offset = %v, want %v", i, gotOff, wantOff)
			}
		}
		// Check 64-byte CANFD without symbol placeholder and with TxRq direction.
		if !frames[1].Frame.Flags.Has(gocan.FrameFD|gocan.FrameBitRateSwitch) ||
			frames[1].Frame.Flags.Has(gocan.FrameErrorStateIndicator) ||
			frames[1].Frame.DataLength() != 64 ||
			frames[1].Frame.Data[63] != 0xab ||
			frames[1].Direction != gocan.DirectionTransmit {
			t.Fatalf("unexpected CANFD frame: %+v", frames[1])
		}
		// Channel 0 mapped to bus 1.
		if frames[2].Bus != 1 || frames[2].Frame.Data[0] != 0xcc {
			t.Fatalf("unexpected channel-0 frame: %+v", frames[2])
		}
		// Expect diagnostics for bad date, truncated payload, FD length mismatch, and channel 0.
		if len(meta.Diagnostics) != 4 {
			t.Fatalf("Diagnostics = %+v, want 4", meta.Diagnostics)
		}
	})

	t.Run("headerless_unix_epoch_and_decimal_base", func(t *testing.T) {
		input := "base dec timestamps absolute\n0.001 1 291 Rx d 2 170 187\n"
		cap, meta, err := asc.Load(strings.NewReader(input), asc.ReadOptions{})
		if err != nil {
			t.Fatalf("asc.Load: %v", err)
		}
		if meta.HasStartTime {
			t.Fatal("HasStartTime = true for headerless trace, want false")
		}
		if !meta.StartTime.Equal(time.Unix(0, 0).UTC()) {
			t.Fatalf("StartTime = %v, want Unix epoch", meta.StartTime)
		}
		fSeq, _, _ := cap.Frames(gocan.Range{})
		frames := slices.Collect(fSeq)
		if len(frames) != 1 || frames[0].Frame.ID != 0x123 ||
			frames[0].Frame.Data[0] != 0xaa || frames[0].Frame.Data[1] != 0xbb ||
			frames[0].Timestamp.UnixNano() != 1_000_000 {
			t.Fatalf("unexpected decimal frame: %+v", frames)
		}
	})

	t.Run("limits_and_bad_base_directive", func(t *testing.T) {
		if _, _, err := asc.Load(strings.NewReader("base octal timestamps absolute\n"), asc.ReadOptions{}); err == nil {
			t.Fatal("accepted invalid base directive")
		}
		longLine := strings.Repeat("a", 200) + "\n"
		if _, _, err := asc.Load(strings.NewReader(longLine), asc.ReadOptions{MaxLineBytes: 64}); !errors.Is(err, asc.ErrLimitExceeded) {
			t.Fatalf("MaxLineBytes err = %v, want ErrLimitExceeded", err)
		}
		many := "0.001 1 100 Rx d 1 aa\n0.002 1 100 Rx d 1 bb\n0.003 1 100 Rx d 1 cc\n"
		capLimit := gocan.NewCapture()
		if _, err := asc.Read(strings.NewReader(many), capLimit.RecordWriter(), asc.ReadOptions{MaxRecords: 2}); !errors.Is(err, asc.ErrLimitExceeded) {
			t.Fatalf("MaxRecords err = %v, want ErrLimitExceeded", err)
		}
		if capLimit.Len() != 2 {
			t.Fatalf("MaxRecords flushed %d records, want 2", capLimit.Len())
		}
		if _, _, err := asc.Load(strings.NewReader(many), asc.ReadOptions{MaxDataBytes: 50}); !errors.Is(err, asc.ErrLimitExceeded) {
			t.Fatalf("MaxDataBytes err = %v, want ErrLimitExceeded", err)
		}
		badLines := "0.001 1 100 Rx d 2 aa\n0.002 1 100 Rx d 2 bb\n0.003 1 100 Rx d 2 cc\n"
		_, meta, err := asc.Load(strings.NewReader(badLines), asc.ReadOptions{MaxDiagnostics: 1})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(meta.Diagnostics) != 1 || meta.DroppedDiagnostics != 2 {
			t.Fatalf("diagnostics = (%d, dropped=%d), want (1, 2)", len(meta.Diagnostics), meta.DroppedDiagnostics)
		}
	})

	t.Run("canfd_layout_remote_error_and_triggerblock_relative_reset", func(t *testing.T) {
		input := strings.Join([]string{
			"date Tue Apr 28 9:00:00.000 am 2026",
			"base hex timestamps relative",
			"Begin Triggerblock Tue Apr 28 9:00:00.000 am 2026",
			"0.100000 CANFD 1 Rx ErrorFrame",
			"0.050000 CANFD 1 Tx 200 - 0 0 4 0 0 0 10 0 0 0 0 0",
			"0.010000 1 123 Rx r Length = 239150 BitCount = 47 ID = 291",
			"End TriggerBlock",
			"Begin Triggerblock Tue Apr 28 9:00:10.000 am 2026",
			"0.200000 1 123 Rx d 1 55",
			"End TriggerBlock",
		}, "\n")

		cap, meta, err := asc.Load(strings.NewReader(input), asc.ReadOptions{Location: time.UTC})
		if err != nil {
			t.Fatalf("asc.Load: %v", err)
		}
		if len(meta.Diagnostics) != 0 {
			t.Fatalf("unexpected diagnostics: %+v", meta.Diagnostics)
		}
		eSeq, _, _ := cap.Events(gocan.Range{})
		events := slices.Collect(eSeq)
		if len(events) != 1 || events[0].Kind != gocan.EventErrorFrame {
			t.Fatalf("events = %+v, want 1 ErrorFrame", events)
		}
		fSeq, _, _ := cap.Frames(gocan.Range{})
		frames := slices.Collect(fSeq)
		if len(frames) != 3 {
			t.Fatalf("frames len = %d, want 3: %+v", len(frames), frames)
		}
		if !frames[0].Frame.Flags.Has(gocan.FrameRemote) || frames[0].Frame.Flags.Has(gocan.FrameFD) || frames[0].Frame.DLC != 4 {
			t.Fatalf("expected classical remote frame from CANFD layout, got %+v", frames[0].Frame)
		}
		if !frames[1].Frame.Flags.Has(gocan.FrameRemote) || frames[1].Frame.DLC != 0 || frames[1].Frame.ID != 0x123 {
			t.Fatalf("expected omitted-DLC classical remote frame with trailing metadata, got %+v", frames[1].Frame)
		}
		wantStart := time.Date(2026, time.April, 28, 9, 0, 0, 0, time.UTC)
		if !meta.HasStartTime || !meta.StartTime.Equal(wantStart) {
			t.Fatalf("multi-trigger Metadata.StartTime = (%v, %t), want first block (%v, true)", meta.StartTime, meta.HasStartTime, wantStart)
		}
		wantThird := time.Date(2026, time.April, 28, 9, 0, 10, 200_000_000, time.UTC)
		if !frames[2].Timestamp.Equal(wantThird) {
			t.Fatalf("second triggerblock timestamp = %v, want %v", frames[2].Timestamp, wantThird)
		}
	})

	t.Run("sorts_out_of_order_frames_chronologically", func(t *testing.T) {
		// Merged multi-channel ASC with out-of-order timestamps (0, 20, 10, 10 ms)
		// must emit monotonically while preserving file order for equal timestamps,
		// and round-trip cleanly into asc.Writer.
		input := strings.Join([]string{
			"date Tue Apr 28 10:00:00.000 2026",
			"base hex timestamps absolute",
			"Begin Triggerblock Tue Apr 28 10:00:00.000 2026",
			"0.000000 1 100 Rx d 8 00 00 00 00 00 00 00 00",
			"0.020000 1 100 Rx d 8 14 00 00 00 00 00 00 00",
			"0.010000 1 100 Rx d 8 0a 01 00 00 00 00 00 00",
			"0.010000 1 100 Rx d 8 0a 02 00 00 00 00 00 00",
			"End TriggerBlock",
		}, "\n")

		cap, meta, err := asc.Load(strings.NewReader(input), asc.ReadOptions{Location: time.UTC})
		if err != nil {
			t.Fatalf("asc.Load: %v", err)
		}
		wantStart := time.Date(2026, time.April, 28, 10, 0, 0, 0, time.UTC)
		if !meta.HasStartTime || !meta.StartTime.Equal(wantStart) {
			t.Fatalf("StartTime = (%v, %t), want (%v, true)", meta.StartTime, meta.HasStartTime, wantStart)
		}
		fSeq, _, _ := cap.Frames(gocan.Range{})
		frames := slices.Collect(fSeq)
		if len(frames) != 4 {
			t.Fatalf("frames len = %d, want 4", len(frames))
		}
		want := []struct {
			ms int64
			b0 byte
			b1 byte
		}{
			{0, 0x00, 0x00},
			{10, 0x0a, 0x01},
			{10, 0x0a, 0x02},
			{20, 0x14, 0x00},
		}
		for i, w := range want {
			gotMS := frames[i].Timestamp.Sub(wantStart).Milliseconds()
			if gotMS != w.ms || frames[i].Frame.Data[0] != w.b0 || frames[i].Frame.Data[1] != w.b1 {
				t.Fatalf("frame[%d] = (%dms, %02x %02x), want (%dms, %02x %02x)",
					i, gotMS, frames[i].Frame.Data[0], frames[i].Frame.Data[1], w.ms, w.b0, w.b1)
			}
		}

		// Must stream directly into asc.Writer without timestamp regression errors.
		var out bytes.Buffer
		w := asc.NewWriter(&out)
		if _, err := cap.WriteRecords(gocan.Range{}, w); err != nil {
			t.Fatalf("asc.Writer rejected sorted capture: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("asc.Writer Close: %v", err)
		}
	})
}
