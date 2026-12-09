package dbc_test

import (
	"bytes"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tomrford/gocan"
	"github.com/tomrford/gocan/dbc"
	"github.com/tomrford/gocan/mf4"
)

// TestByteArraySignalsThroughMF4 carries signals wider than 64 bits, modelled
// on a CAN FD K-matrix that declares ID strings and opaque payloads as single
// wide integers, from encoding through an MF4 recording with the rewritten DBC
// attached and back to decoded bytes. The MF4 file is the test's artifact.
func TestByteArraySignalsThroughMF4(t *testing.T) {
	db, err := dbc.ParseFile("testdata/bytes.dbc")
	if err != nil {
		t.Fatal(err)
	}
	meter := mustMessage(t, db, "MeterID")
	ident := mustMessage(t, db, "Ident")
	mixed := mustMessage(t, db, "Mixed")
	overlap := mustMessage(t, db, "Overlap")

	meterIDs := [][]byte{[]byte("DE*BRU*M0123456789ABCDEFGHIJKLMN"), []byte("DE*BRU*M9876543210NMLKJIHGFEDCBA")}
	var evseID, renamedEVSEID [40]byte
	copy(evseID[:], "DE*ABC*E1234567*890")
	copy(renamedEVSEID[:], "NL*XYZ*E7654321")
	unaligned := make([]byte, 13)
	for index := range unaligned {
		unaligned[index] = byte(0x11*index + 1)
	}
	unaligned[12] = 0x0f // 100 bits leave the top nibble of the last byte unused.
	motorola := make([]byte, 16)
	for index := range motorola {
		motorola[index] = byte(7*index + 3)
	}

	// A byte-aligned Intel byte array is the frame's bytes in order.
	var meterFrames []gocan.Frame
	for _, id := range meterIDs {
		frame, err := meter.Encode(dbc.Values{"MeterID": id})
		if err != nil {
			t.Fatalf("Encode MeterID: %v", err)
		}
		if frame.Flags != gocan.FrameExtended|gocan.FrameFD|gocan.FrameBitRateSwitch || frame.DataLength() != 32 || !bytes.Equal(frame.Data[:32], id) {
			t.Fatalf("MeterID frame = %#v, want the ID bytes verbatim", frame)
		}
		meterFrames = append(meterFrames, frame)
	}

	// Narrow neighbours share the message, and Patch keeps the bits it does not
	// change. Fixed-size byte arrays are accepted like slices.
	identFrame, err := ident.Encode(dbc.Values{"Counter": 1, "Status": 0x5a, "EVSEID": evseID, "Tail": 0xee})
	if err != nil {
		t.Fatalf("Encode Ident: %v", err)
	}
	if identFrame.Data[0] != 1 || identFrame.Data[1] != 0x5a || !bytes.Equal(identFrame.Data[2:42], evseID[:]) || identFrame.Data[42] != 0xee {
		t.Fatalf("Ident payload = % x", identFrame.Data[:48])
	}
	renamed := identFrame
	if err := ident.Patch(&renamed, dbc.Values{"EVSEID": renamedEVSEID[:]}); err != nil {
		t.Fatalf("Patch EVSEID: %v", err)
	}
	if err := ident.Patch(&renamed, dbc.Values{"Counter": 2}); err != nil {
		t.Fatalf("Patch Counter: %v", err)
	}
	if renamed.Data[0] != 2 || renamed.Data[1] != 0x5a || !bytes.Equal(renamed.Data[2:42], renamedEVSEID[:]) || renamed.Data[42] != 0xee {
		t.Fatalf("patched Ident payload = % x", renamed.Data[:48])
	}

	// An unaligned Intel array is the little-endian integer shifted into place;
	// an aligned Motorola array is again the frame's bytes in order.
	mixedFrame, err := mixed.Encode(dbc.Values{"Selector": 1, "Unaligned": unaligned, "Motorola": motorola, "Narrow": 0xc3})
	if err != nil {
		t.Fatalf("Encode Mixed: %v", err)
	}
	want := new(big.Int).SetBytes(reversed(unaligned))
	want.Lsh(want, 4).Or(want, big.NewInt(1))
	want.Or(want, new(big.Int).Lsh(big.NewInt(0xc3), 504))
	wantPayload := reversed(want.FillBytes(make([]byte, 64)))
	copy(wantPayload[13:29], motorola)
	if !bytes.Equal(mixedFrame.Data[:64], wantPayload) {
		t.Fatalf("Mixed payload =\n% x\nwant\n% x", mixedFrame.Data[:64], wantPayload)
	}

	for _, test := range []struct {
		message *dbc.Message
		values  dbc.Values
		err     error
	}{
		{meter, dbc.Values{"MeterID": meterIDs[0][:31]}, dbc.ErrInvalidValue},
		{meter, dbc.Values{"MeterID": append(slices.Clone(meterIDs[0]), 0)}, dbc.ErrInvalidValue},
		{meter, dbc.Values{"MeterID": string(meterIDs[0])}, dbc.ErrInvalidValue},
		{meter, dbc.Values{"MeterID": uint64(0)}, dbc.ErrInvalidValue},
		{mixed, dbc.Values{"Selector": 1, "Unaligned": append(slices.Clone(unaligned[:12]), 0x1f), "Motorola": motorola, "Narrow": 0}, dbc.ErrInvalidValue},
		// Signals wider than 64 bits are raw bytes only; scaled, signed or
		// labelled ones are unsupported on their own path without disabling
		// the rest of the message.
		{mixed, dbc.Values{"Selector": 2, "Narrow": 0}, dbc.ErrUnsupportedSignal},
		{mixed, dbc.Values{"Selector": 2, "Scaled": make([]byte, 63), "Narrow": 0}, dbc.ErrUnsupportedSignal},
		{mixed, dbc.Values{"Selector": 3, "Signed": make([]byte, 12), "Narrow": 0}, dbc.ErrUnsupportedSignal},
		// Overlapping signals make a message unwritable even when the overlap
		// lies beyond the first two 64-bit words of the wider signal.
		{overlap, dbc.Values{"Blob": make([]byte, 32), "Late": 0}, dbc.ErrUnsupportedMessage},
	} {
		if _, err := test.message.Encode(test.values); !errors.Is(err, test.err) {
			t.Fatalf("%s Encode(%v) error = %v, want %v", test.message.Name, test.values, err, test.err)
		}
	}
	unchanged := mixedFrame
	if err := mixed.Patch(&unchanged, dbc.Values{"Selector": 4}); !errors.Is(err, dbc.ErrUnsupportedSignal) || unchanged != mixedFrame {
		t.Fatalf("Patch onto the Labelled path = %v", err)
	}
	// Scaled even overlaps Narrow on its own path without stopping path 1
	// from encoding above, and it is unsupported only where it is active.
	if _, err := mixed.Decode(mixedFrame, "Scaled"); !errors.Is(err, dbc.ErrInactiveSignal) {
		t.Fatalf("Decode inactive Scaled error = %v", err)
	}
	scaledPath := mixedFrame
	scaledPath.Data[0] = scaledPath.Data[0]&^0x0f | 2
	if _, err := mixed.Decode(scaledPath, "Scaled"); !errors.Is(err, dbc.ErrUnsupportedSignal) {
		t.Fatalf("Decode active Scaled error = %v", err)
	}
	if narrow, err := mixed.Decode(scaledPath, "Narrow"); err != nil || narrow != uint64(0xc3) {
		t.Fatalf("Decode Narrow beside Scaled = %v, %v", narrow, err)
	}

	// A value sliced from the frame it patches is read before any bit moves,
	// even when the signal's bits land after the ones they are read from.
	shifted := mixedFrame
	shifted.Data[12] &= 0x0f // keep the 100-bit value's unused nibble clear
	source := slices.Clone(shifted.Data[:13])
	if err := mixed.Patch(&shifted, dbc.Values{"Unaligned": shifted.Data[:13]}); err != nil {
		t.Fatalf("Patch Unaligned from its own frame: %v", err)
	}
	if got := decodeBytes(t, mixed, shifted, "Unaligned"); !bytes.Equal(got, source) {
		t.Fatalf("Patch Unaligned from its own frame = % x, want % x", got, source)
	}
	if shifted.Data[0]&0x0f != 1 || !bytes.Equal(shifted.Data[13:64], mixedFrame.Data[13:64]) {
		t.Fatal("Patch Unaligned changed bits outside the signal")
	}
	if _, err := meter.SignalDecoder("MeterID"); !errors.Is(err, dbc.ErrUnsupportedSignal) {
		t.Fatalf("numeric SignalDecoder for MeterID error = %v", err)
	}
	overlapFrame, err := gocan.NewFrame(overlap.ID, bytes.Repeat([]byte{0xa5}, 64), gocan.FrameExtended|gocan.FrameFD)
	if err != nil {
		t.Fatal(err)
	}
	if late, err := overlap.Decode(overlapFrame, "Late"); err != nil || late != uint64(0xa5) {
		t.Fatalf("Decode Late = %v, %v", late, err)
	}

	// Record every frame with the rewritten DBC attached, then decode only what
	// the file holds.
	var written bytes.Buffer
	if err := db.Write(&written); err != nil {
		t.Fatalf("Write: %v", err)
	}
	path := filepath.Join(t.TempDir(), "byte-arrays.mf4")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := mf4.NewWriter(file, mf4.Config{Databases: []mf4.Database{{Bus: 1, Name: "bytes.dbc", Data: written.Bytes()}}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.December, 9, 0, 0, 0, 0, time.UTC)
	for index, frame := range []gocan.Frame{meterFrames[0], identFrame, mixedFrame, renamed, meterFrames[1]} {
		if err := writer.WriteFrame(gocan.FrameEvent{Bus: 1, Timestamp: start.Add(time.Duration(index) * 10 * time.Millisecond), Direction: gocan.DirectionReceive, Frame: frame}); err != nil {
			t.Fatalf("WriteFrame %d: %v", index, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	recording, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recording.Close()
	info, err := recording.Stat()
	if err != nil {
		t.Fatal(err)
	}
	capture, metadata, err := mf4.Load(recording, info.Size(), mf4.ReadOptions{})
	if err != nil {
		t.Fatalf("mf4.Load: %v", err)
	}
	if len(metadata.Databases) != 1 {
		t.Fatalf("attached databases = %d, want 1", len(metadata.Databases))
	}
	recorded, err := dbc.Parse(metadata.Databases[0].Name, bytes.NewReader(metadata.Databases[0].Data))
	if err != nil {
		t.Fatalf("Parse attached DBC: %v", err)
	}
	meter, ident, mixed = mustMessage(t, recorded, "MeterID"), mustMessage(t, recorded, "Ident"), mustMessage(t, recorded, "Mixed")

	events, _, err := capture.Frames(gocan.Range{})
	if err != nil {
		t.Fatal(err)
	}
	var decodedMeterIDs, decodedEVSEIDs [][]byte
	for event := range events {
		switch event.Frame.ID {
		case meter.ID:
			decodedMeterIDs = append(decodedMeterIDs, decodeBytes(t, meter, event.Frame, "MeterID"))
		case ident.ID:
			decodedEVSEIDs = append(decodedEVSEIDs, decodeBytes(t, ident, event.Frame, "EVSEID"))
		case mixed.ID:
			if got := decodeBytes(t, mixed, event.Frame, "Unaligned"); !bytes.Equal(got, unaligned) {
				t.Fatalf("recorded Unaligned = % x, want % x", got, unaligned)
			}
			if got := decodeBytes(t, mixed, event.Frame, "Motorola"); !bytes.Equal(got, motorola) {
				t.Fatalf("recorded Motorola = % x, want % x", got, motorola)
			}
			if narrow, err := mixed.Decode(event.Frame, "Narrow"); err != nil || narrow != uint64(0xc3) {
				t.Fatalf("recorded Narrow = %v, %v", narrow, err)
			}
		}
	}
	if !slices.EqualFunc(decodedMeterIDs, meterIDs, bytes.Equal) {
		t.Fatalf("recorded meter IDs = %q, want %q", decodedMeterIDs, meterIDs)
	}
	if !slices.EqualFunc(decodedEVSEIDs, [][]byte{evseID[:], renamedEVSEID[:]}, bytes.Equal) {
		t.Fatalf("recorded EVSE IDs = %q", decodedEVSEIDs)
	}

	// Numeric series leave byte arrays out unless asked for by name.
	series, _, err := ident.DecodeSeries(capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1})
	if err != nil {
		t.Fatalf("DecodeSeries Ident: %v", err)
	}
	var names []string
	for _, signal := range series {
		names = append(names, signal.Name)
	}
	if !slices.Equal(names, []string{"Counter", "Status", "Tail"}) || !slices.Equal(series[0].Values, []float64{1, 2}) {
		t.Fatalf("Ident series = %+v", series)
	}
	if _, _, err := ident.DecodeSeries(capture, gocan.Range{}, dbc.SeriesOptions{Bus: 1}, "EVSEID"); !errors.Is(err, dbc.ErrUnsupportedSignal) {
		t.Fatalf("DecodeSeries EVSEID error = %v", err)
	}
	t.Logf("artifact: %s", path)
}

func mustMessage(t *testing.T, db *dbc.Database, name string) *dbc.Message {
	t.Helper()
	message, ok := db.MessageByName(name)
	if !ok {
		t.Fatalf("message %q was not resolved", name)
	}
	return message
}

// decodeBytes decodes a byte-array signal and checks that the result does not
// alias the frame.
func decodeBytes(t *testing.T, message *dbc.Message, frame gocan.Frame, name string) []byte {
	t.Helper()
	value, err := message.Decode(frame, name)
	if err != nil {
		t.Fatalf("Decode %s: %v", name, err)
	}
	decoded, ok := value.([]byte)
	if !ok {
		t.Fatalf("Decode %s = %T, want []byte", name, value)
	}
	original := slices.Clone(decoded)
	decoded[0] ^= 0xff
	if again, err := message.Decode(frame, name); err != nil || !bytes.Equal(again.([]byte), original) {
		t.Fatalf("Decode %s result aliases the frame", name)
	}
	return original
}

func reversed(data []byte) []byte {
	result := slices.Clone(data)
	slices.Reverse(result)
	return result
}
