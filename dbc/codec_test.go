package dbc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/tomrford/gocan"
)

func BenchmarkMessageCodecCompilation(b *testing.B) {
	for _, test := range []struct {
		name   string
		length uint32
		count  int
		width  uint32
	}{
		{"classic", 8, 8, 8},
		{"FD", 64, 32, 16},
		{"transported", 1785, 128, 64},
		{"sparse", math.MaxUint32, 2, 64},
	} {
		b.Run(test.name, func(b *testing.B) {
			message := Message{Length: test.length}
			for index := range test.count {
				message.Signals = append(message.Signals, Signal{
					Name: fmt.Sprintf("Signal%d", index), StartBit: uint32(index) * test.width,
					BitLength: test.width, ByteOrder: LittleEndian, Factor: 1,
				})
			}
			indexes := make(map[string]int, len(message.Signals))
			for i, signal := range message.Signals {
				indexes[signal.Name] = i
			}
			b.ReportAllocs()
			for b.Loop() {
				codec, err := compileMessageCodec(&message, indexes)
				if err != nil {
					b.Fatal(err)
				}
				if codec.err != nil || codec.writeErr != nil {
					b.Fatalf("compile: %v, %v", codec.err, codec.writeErr)
				}
			}
		})
	}
}

func TestMessageCodecLifecycle(t *testing.T) {
	db := parseFixture(t, "testdata/codec.dbc")
	command, ok := db.MessageByName("Command")
	if !ok {
		t.Fatal("Command message was not resolved")
	}

	values := Values{
		"Enable":        true,
		"Mode":          "Torque",
		"Temperature":   25.5,
		"BigEndian":     uint64(0xabcd),
		"SignedCounter": int64(-2),
	}
	frame, err := command.Encode(values)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	wantData := [gocan.MaxDataLength]byte{0x03, 0x8f, 0x02, 0xab, 0xcd, 0xfe, 0x00, 0x00}
	if frame.ID != 0x123 || frame.DLC != 8 || frame.Flags != 0 || frame.Data != wantData {
		t.Fatalf("encoded frame = %#v, want ID 0x123 and data % x", frame, wantData[:8])
	}
	decoder := json.NewDecoder(strings.NewReader(`{"Enable":true,"Mode":1,"Temperature":25.5,"BigEndian":43981.0,"SignedCounter":-2e0}`))
	decoder.UseNumber()
	if err := decoder.Decode(&values); err != nil {
		t.Fatal(err)
	}
	if jsonFrame, err := command.Encode(values); err != nil || jsonFrame != frame {
		t.Fatalf("Encode JSON Command = %#v, %v; want %#v", jsonFrame, err, frame)
	}
	if payload, err := command.EncodePayload(values); err != nil || !bytes.Equal(payload, frame.Data[:command.Length]) {
		t.Fatalf("EncodePayload Command = % x, %v; want % x", payload, err, frame.Data[:command.Length])
	}

	assertDecoded(t, command, frame, "Enable", uint64(1))
	assertDecoded(t, command, frame, "Mode", "Torque")
	assertDecoded(t, command, frame, "Temperature", 25.5)
	assertDecoded(t, command, frame, "BigEndian", uint64(0xabcd))
	assertDecoded(t, command, frame, "SignedCounter", int64(-2))

	frame.DLC = 15
	if err := command.Patch(&frame, Values{"Temperature": 50.0}); err != nil {
		t.Fatalf("Patch: %v", err)
	}
	assertDecoded(t, command, frame, "Temperature", 50.0)

	if err := command.Patch(&frame, Values{"Temperature": json.Number("50.03")}); err != nil {
		t.Fatalf("Patch off-grid Temperature: %v", err)
	}
	assertDecoded(t, command, frame, "Temperature", 50.0)

	if err := command.Patch(&frame, Values{"SignedCounter": "SNA"}); err != nil {
		t.Fatalf("Patch SNA: %v", err)
	}
	assertDecoded(t, command, frame, "SignedCounter", "SNA")

	type modeLabel string
	if err := command.Patch(&frame, Values{"Mode": modeLabel("Off")}); err != nil {
		t.Fatalf("Patch named string Mode: %v", err)
	}
	assertDecoded(t, command, frame, "Mode", "Off")

	if _, err := command.Encode(Values{"Enable": true}); !errors.Is(err, ErrMissingValue) {
		t.Fatalf("incomplete Encode error = %v", err)
	}
	beforeInvalidPatch := frame
	if err := command.Patch(&frame, Values{"Mode": "Unknown"}); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("unknown value description error = %v", err)
	}
	if err := command.Patch(&frame, Values{"Temperature": 300.0}); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("out-of-range Patch error = %v", err)
	}
	if err := command.Patch(&frame, Values{"SignedCounter": uint64(math.MaxUint64)}); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("unsigned overflow into SignedCounter error = %v", err)
	}
	for _, value := range []json.Number{"-1", "65536", "1.00000000000000000001", "NaN"} {
		if err := command.Patch(&frame, Values{"BigEndian": value}); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Patch accepted invalid BigEndian number %q", value)
		}
	}
	if frame != beforeInvalidPatch {
		t.Fatal("failed Patch modified frame")
	}

	floatStatus, ok := db.MessageByName("FloatStatus")
	if !ok {
		t.Fatal("FloatStatus message was not resolved")
	}
	floatFrame, err := floatStatus.Encode(Values{"Ratio": json.Number("0.25")})
	if err != nil {
		t.Fatalf("Encode FloatStatus: %v", err)
	}
	assertDecoded(t, floatStatus, floatFrame, "Ratio", 0.25)

	// A declared limit encodes even when its raw value does not scale back
	// exactly (1023*0.1 is 102.30000000000001), and a decoded value encodes
	// back to the same bits.
	gauge, ok := db.MessageByName("Gauge")
	if !ok {
		t.Fatal("Gauge message was not resolved")
	}
	gaugeFrame, err := gauge.Encode(Values{"Level": 102.3, "Ratio": 2.55})
	if err != nil {
		t.Fatalf("Encode Gauge at its declared maxima: %v", err)
	}
	wantGaugeData := [gocan.MaxDataLength]byte{0xff, 0x03, 0xff}
	if gaugeFrame.Data != wantGaugeData {
		t.Fatalf("encoded Gauge data = % x, want % x", gaugeFrame.Data[:3], wantGaugeData[:3])
	}
	for _, name := range []string{"Level", "Ratio"} {
		decoded, err := gauge.Decode(gaugeFrame, name)
		if err != nil {
			t.Fatalf("Decode Gauge %s: %v", name, err)
		}
		if err := gauge.Patch(&gaugeFrame, Values{name: decoded}); err != nil || gaugeFrame.Data != wantGaugeData {
			t.Fatalf("Patch Gauge %s with its decoded value %v = % x, %v; want % x", name, decoded, gaugeFrame.Data[:3], err, wantGaugeData[:3])
		}
	}
	for _, level := range []float64{-0.04, 102.34, 102.4} {
		if _, err := gauge.Encode(Values{"Level": level, "Ratio": 0.0}); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Encode Gauge Level %v error = %v, want ErrInvalidValue", level, err)
		}
	}

	// The minimum lies between steps. It rounds to -10.1 on the wire,
	// but requesting -10.1 directly is outside the physical range.
	falling, ok := db.MessageByName("Falling")
	if !ok {
		t.Fatal("Falling message was not resolved")
	}
	for _, input := range []float64{-10.06, -10.06 - 5e-8} {
		frame, err := falling.Encode(Values{"Level": input})
		if err != nil || frame.Data[0] != 101 {
			t.Fatalf("Encode Falling %v = %v, %v, want raw 101", input, frame, err)
		}
	}
	for _, input := range []float64{-10.06 - 2e-7, -10.1} {
		if _, err := falling.Encode(Values{"Level": input}); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Encode Falling %v error = %v, want ErrInvalidValue", input, err)
		}
	}

	signedStatus, ok := db.MessageByName("SignedStatus")
	if !ok {
		t.Fatal("SignedStatus message was not resolved")
	}
	const minSigned63 = -(int64(1) << 62)
	signedFrame, err := signedStatus.Encode(Values{"Signed63": minSigned63})
	if err != nil {
		t.Fatalf("Encode SignedStatus: %v", err)
	}
	wantSignedData := [gocan.MaxDataLength]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x40}
	if signedFrame.Data != wantSignedData {
		t.Fatalf("encoded SignedStatus data = % x, want % x", signedFrame.Data[:8], wantSignedData[:8])
	}
	assertDecoded(t, signedStatus, signedFrame, "Signed63", minSigned63)

	fast, ok := db.MessageByName("FastStatus")
	if !ok {
		t.Fatal("FastStatus message was not resolved")
	}
	const payload = uint64(0xfedcba9876543210)
	fastValues := Values{"Payload": payload, "Tail": uint64(0x5a)}
	fd, err := fast.Encode(fastValues)
	if err != nil {
		t.Fatalf("Encode FastStatus: %v", err)
	}
	wantFlags := gocan.FrameExtended | gocan.FrameFD | gocan.FrameBitRateSwitch
	if fd.Flags != wantFlags || fd.DLC != 9 || fd.DataLength() != 12 || fd.Data[8] != 0x5a {
		t.Fatalf("encoded CAN FD frame = %#v", fd)
	}
	assertDecoded(t, fast, fd, "Payload", payload)
	if payload, err := fast.EncodePayload(fastValues); err != nil || !bytes.Equal(payload, fd.Data[:fast.Length]) {
		t.Fatalf("EncodePayload FastStatus = % x, %v; want % x", payload, err, fd.Data[:fast.Length])
	}
	beforeInvalidFD := fd
	if err := fast.Patch(&fd, Values{"Payload": int64(-1)}); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("negative int64 into unsigned 64-bit Payload error = %v", err)
	}
	if fd != beforeInvalidFD {
		t.Fatal("failed Patch modified CAN FD frame")
	}
	if err := fast.Patch(&fd, Values{"Payload": json.Number("1.8446744073709551615e19")}); err != nil {
		t.Fatalf("Patch JSON uint64 maximum: %v", err)
	}
	if !bytes.Equal(fd.Data[:8], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}) || fd.Data[8] != 0x5a {
		t.Fatalf("Patch JSON uint64 maximum = % x", fd.Data[:9])
	}

	wide, ok := db.MessageByName("WideData")
	if !ok {
		t.Fatal("WideData message was not resolved")
	}
	if _, err := wide.Encode(Values{"Payload": uint64(0)}); !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("wide signal Encode error = %v", err)
	}
	if payload, err := wide.EncodePayload(Values{"Payload": uint64(0)}); payload != nil || !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("wide signal EncodePayload = % x, %v", payload, err)
	}
}

func TestWideScaledLimitRoundTrip(t *testing.T) {
	const source = `BO_ 1 Rising: 6 ECU
 SG_ Level : 0|48@1+ (0.01,0) [0|2814749767106.55] "" ECU
BO_ 2 Falling: 6 ECU
 SG_ Level : 0|48@1+ (-0.01,0) [-2814749767106.55|0] "" ECU
BO_ 3 Exact: 1 ECU
 SG_ Level : 0|8@1+ (1,4503599627370496) [4503599627370496|4503599627370497] "" ECU
BO_ 4 Between: 1 ECU
 SG_ Level : 0|8@1+ (4,4503599627370496) [4503599627370496|4503599627370499] "" ECU
BO_ 5 Inward: 1 ECU
 SG_ Level : 0|8@1+ (4.5,4503599627370496) [4503599627370496|4503599627370499] "" ECU
BO_ 6 Shifted: 6 ECU
 SG_ Level : 0|48@1+ (0.01,2200000000000) [2200000000000|4200000000000.03] "" ECU
`
	db, err := Parse("wide.dbc", strings.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		index int
		limit float64
		raw   []byte
	}{
		{0, 2814749767106.55, bytes.Repeat([]byte{0xff}, 6)},
		{1, -2814749767106.55, bytes.Repeat([]byte{0xff}, 6)},
		{5, 4200000000000.03, []byte{0x03, 0x80, 0xf4, 0x20, 0xe6, 0xb5}},
	} {
		m, limit := &db.Messages[test.index], test.limit
		full, err := m.Encode(Values{"Level": limit})
		if err != nil || !bytes.Equal(full.Data[:6], test.raw) {
			t.Fatalf("encode %v: %v, %v", limit, full, err)
		}
		decoded, err := m.Decode(full, "Level")
		if err != nil || decoded == limit {
			t.Fatalf("decode %v: %v, %v", limit, decoded, err)
		}
		again, err := m.Encode(Values{"Level": decoded})
		if err != nil || again != full {
			t.Errorf("re-encode %v: %v, %v", decoded, again, err)
		}
		outside := math.Nextafter(decoded.(float64), math.Copysign(math.Inf(1), limit))
		if _, err := m.Encode(Values{"Level": outside}); !errors.Is(err, ErrInvalidValue) {
			t.Errorf("accepted %v beyond the decoded limit", outside)
		}
	}
	// Here one adjacent float is a whole extra raw step.
	if _, err := db.Messages[2].Encode(Values{"Level": 4503599627370498.0}); !errors.Is(err, ErrInvalidValue) {
		t.Fatal("accepted the next raw step")
	}
	for _, m := range db.Messages[3:5] {
		if frame, err := m.Encode(Values{"Level": 4503599627370499.0}); err != nil || frame.Data[0] != 1 {
			t.Errorf("%s: encode maximum: %v, %v", m.Name, frame, err)
		}
		if _, err := m.Encode(Values{"Level": 4503599627370500.0}); !errors.Is(err, ErrInvalidValue) {
			t.Errorf("%s: accepted a value above the between-step maximum", m.Name)
		}
	}
}

func TestMultiplexedPatchAndJ1939(t *testing.T) {
	db := parseFixture(t, "testdata/multiplex_j1939.dbc")
	multiplexed, ok := db.MessageByName("NestedMux")
	if !ok {
		t.Fatal("NestedMux message was not resolved")
	}
	frame, err := multiplexed.Encode(Values{
		"RootA":         uint64(2),
		"ChildSelector": uint64(3),
		"Leaf":          uint64(44),
		"RootB":         uint64(7),
		"Other":         uint64(55),
	})
	if err != nil {
		t.Fatalf("Encode NestedMux: %v", err)
	}
	assertDecoded(t, multiplexed, frame, "Leaf", uint64(44))
	assertDecoded(t, multiplexed, frame, "Other", uint64(55))

	inactive := frame
	if err := multiplexed.Patch(&inactive, Values{"RootA": uint64(1)}); err != nil {
		t.Fatalf("Patch to inactive branch: %v", err)
	}
	if value, err := multiplexed.Decode(inactive, "Leaf"); value != nil || !errors.Is(err, ErrInactiveSignal) {
		t.Fatalf("inactive Decode error = %v", err)
	}
	for _, test := range []struct {
		payload []byte
		signal  string
		value   any
		err     error
	}{
		{[]byte{1}, "Leaf", nil, ErrInactiveSignal},
		{[]byte{1}, "ChildSelector", nil, ErrInactiveSignal},
		{inactive.Data[:multiplexed.Length], "Leaf", nil, ErrInactiveSignal},
		{[]byte{2, 2}, "Leaf", nil, ErrInactiveSignal},
		{[]byte{2, 3, 44}, "Leaf", uint64(44), nil},
		// Absent multiplexors and absent signal bits both mean the payload is
		// too short, which is not an inactive signal.
		{nil, "Leaf", nil, ErrFrameMismatch},
		{[]byte{2}, "Leaf", nil, ErrFrameMismatch},
		{[]byte{2, 3}, "Leaf", nil, ErrFrameMismatch},
		{[]byte{2}, "ChildSelector", nil, ErrFrameMismatch},
		{[]byte{1}, "Unknown", nil, ErrUnknownSignal},
		{make([]byte, 9), "Leaf", nil, ErrFrameMismatch},
	} {
		value, err := multiplexed.DecodePayload(test.payload, test.signal)
		if value != test.value || !errors.Is(err, test.err) {
			t.Fatalf("DecodePayload(% x, %q) = %v, %v; want %v, %v", test.payload, test.signal, value, err, test.value, test.err)
		}
		if test.err != ErrInactiveSignal && errors.Is(err, ErrInactiveSignal) {
			t.Fatalf("DecodePayload(% x, %q) error %v reports an inactive signal", test.payload, test.signal, err)
		}
	}
	short := inactive
	short.DLC = 1
	if _, err := multiplexed.Decode(short, "Leaf"); !errors.Is(err, ErrFrameMismatch) || errors.Is(err, ErrInactiveSignal) {
		t.Fatalf("short inactive frame Decode error = %v", err)
	}
	if err := multiplexed.Patch(&inactive, Values{"RootA": uint64(2)}); !errors.Is(err, ErrMissingValue) {
		t.Fatalf("incomplete path change error = %v", err)
	}
	if err := multiplexed.Patch(&inactive, Values{"Leaf": uint64(1)}); !errors.Is(err, ErrInactiveSignal) {
		t.Fatalf("inactive Patch error = %v, want %v", err, ErrInactiveSignal)
	}
	reactivated := inactive
	err = multiplexed.Patch(&reactivated, Values{
		"RootA":         uint64(2),
		"ChildSelector": uint64(4),
		"Leaf":          uint64(99),
	})
	if err != nil {
		t.Fatalf("Patch to active branch: %v", err)
	}
	assertDecoded(t, multiplexed, reactivated, "Leaf", uint64(99))
	assertDecoded(t, multiplexed, reactivated, "Other", uint64(55))

	j1939, ok := db.MessageByName("EngineTemperature")
	if !ok {
		t.Fatal("EngineTemperature message was not resolved")
	}
	j1939Frame, err := j1939.Encode(Values{"Coolant": 60.0})
	if err != nil {
		t.Fatalf("Encode EngineTemperature: %v", err)
	}
	if j1939Frame.ID != 0x18feee80 || !j1939Frame.Flags.Has(gocan.FrameExtended) {
		t.Fatalf("encoded J1939 frame = %#v", j1939Frame)
	}
	assertDecoded(t, j1939, j1939Frame, "Coolant", 60.0)
	j1939Frame.ID = 0x0cfeee21
	assertDecoded(t, j1939, j1939Frame, "Coolant", 60.0)
	if err := j1939.Patch(&j1939Frame, Values{"Coolant": 70.0}); err != nil {
		t.Fatalf("Patch another source: %v", err)
	}
	assertDecoded(t, j1939, j1939Frame, "Coolant", 70.0)
	j1939Frame.ID = 0x0cfeef21
	if _, err := j1939.Decode(j1939Frame, "Coolant"); !errors.Is(err, ErrFrameMismatch) {
		t.Fatal("decoded another PGN")
	}
}

func TestFrameAttributesWithoutDefinitions(t *testing.T) {
	const source = `BO_ 512 Example: 2 ECU
 SG_ Counter : 0|8@1+ (1,0) [0|255] "" ECU
BA_ "VFrameFormat" BO_ 512 14;
BA_ "CANFD_BRS" BO_ 512 1;
`
	for _, format := range []string{"14", "014", `"StandardCAN_FD"`} {
		input := strings.Replace(source, "512 14;", "512 "+format+";", 1)
		db, err := Parse("short-fd.dbc", strings.NewReader(input))
		if err != nil {
			t.Errorf("%q: %v", format, err)
			continue
		}
		message := &db.Messages[0]
		frame, err := message.Encode(Values{"Counter": uint64(42)})
		if err != nil {
			t.Errorf("%q: %v", format, err)
			continue
		}
		if frame.Flags != gocan.FrameFD|gocan.FrameBitRateSwitch || frame.DLC != 2 {
			t.Fatalf("encoded flags %v and DLC %d, want FD with BRS and DLC 2", frame.Flags, frame.DLC)
		}
		assertDecoded(t, message, frame, "Counter", uint64(42))
	}
	for _, input := range []string{
		strings.Replace(source, "512 14;", `512 "Bogus";`, 1),
		strings.Replace(source, "512 14;", "512 14.0;", 1),
		strings.Replace(source, "512 1;", "512 1.0;", 1),
	} {
		if _, err := Parse("invalid.dbc", strings.NewReader(input)); err == nil {
			t.Errorf("accepted invalid frame attributes in %s", input)
		}
	}
}

func TestClassicIgnoresCANFDBRSDefault(t *testing.T) {
	source := "BU_: ECU\n" +
		"BO_ 256 Classic: 8 ECU\n" +
		" SG_ Value : 0|8@1+ (1,0) [0|255] \"\" ECU\n" +
		"BA_DEF_ BO_ \"CANFD_BRS\" ENUM \"0\",\"1\";\n" +
		"BA_DEF_DEF_ \"CANFD_BRS\" \"1\";\n"

	database, err := Parse("real-world.dbc", strings.NewReader(source))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	classic, ok := database.MessageByName("Classic")
	if !ok {
		t.Fatal("Classic message was not resolved")
	}
	frame, err := classic.Encode(Values{"Value": uint64(7)})
	if err != nil {
		t.Fatalf("Encode Classic: %v", err)
	}
	if frame.Flags != 0 {
		t.Fatalf("Classic flags = %v, want no CAN FD or BRS flags", frame.Flags)
	}
	assertDecoded(t, classic, frame, "Value", uint64(7))
}

func TestMessagesByPGNCanonicalisesPDU1Identifiers(t *testing.T) {
	const source = "BU_: ECU\n" +
		"BO_ 2564432256 First: 8 ECU\n" +
		" SG_ Value : 0|8@1+ (1,0) [0|255] \"\" ECU\n" +
		"BO_ 2564432513 Second: 8 ECU\n" +
		" SG_ Value : 0|8@1+ (1,0) [0|255] \"\" ECU\n" +
		"BA_DEF_ BO_ \"VFrameFormat\" ENUM \"StandardCAN\",\"ExtendedCAN\",\"reserved\",\"J1939PG\";\n" +
		"BA_ \"VFrameFormat\" BO_ 2564432256 3;\n" +
		"BA_ \"VFrameFormat\" BO_ 2564432513 3;\n"
	database, err := Parse("pdu1.dbc", strings.NewReader(source))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	matches := database.MessagesByPGN(0xda00)
	if len(matches) != 2 || matches[0].Name != "First" || matches[1].Name != "Second" {
		t.Fatalf("MessagesByPGN = %#v", matches)
	}
}

func TestMessageByIDLookup(t *testing.T) {
	database := parseFixture(t, "testdata/codec.dbc")
	if message, ok := database.MessageByID(0x123, false); !ok || message.Name != "Command" {
		t.Fatalf("standard identifier 0x123 = %v, %t; want Command", message, ok)
	}
	if _, ok := database.MessageByID(0x123, true); ok {
		t.Fatal("standard identifier 0x123 matched an extended lookup")
	}
	if _, ok := database.MessageByID(0x1abcde, false); ok {
		t.Fatal("extended identifier 0x1abcde matched a standard lookup")
	}
	if message, ok := database.MessageByID(0x1abcde, true); !ok || message.Name != "FastStatus" {
		t.Fatalf("extended identifier 0x1abcde = %v, %t; want FastStatus", message, ok)
	}
	if _, ok := database.MessageByID(0x125, false); ok {
		t.Fatal("unknown identifier 0x125 resolved a message")
	}

	for index := range database.Messages {
		message := &database.Messages[index]
		found, ok := database.MessageByID(message.ID, message.Extended)
		if !ok || found != message {
			t.Fatalf("MessageByID(%#x, %t) did not return message %q", message.ID, message.Extended, message.Name)
		}
	}

	j1939Database := parseFixture(t, "testdata/multiplex_j1939.dbc")
	engine, ok := j1939Database.MessageByName("EngineTemperature")
	if !ok {
		t.Fatal("EngineTemperature message was not resolved")
	}
	if engine.Format != FrameFormatJ1939 || engine.ID != 0x18feee80 {
		t.Fatalf("EngineTemperature = format %d identifier %#x, want J1939 0x18feee80", engine.Format, engine.ID)
	}
	found, ok := j1939Database.MessageByID(engine.ID, engine.Extended)
	if !ok || found != engine {
		t.Fatalf("MessageByID(%#x, %t) = %v, %t; want EngineTemperature", engine.ID, engine.Extended, found, ok)
	}

	var missing *Database
	if _, ok := missing.MessageByID(0x123, false); ok {
		t.Fatal("a nil database resolved a message")
	}
}

func TestLongJ1939PayloadDecode(t *testing.T) {
	source := "BU_: ECU\n" +
		"BO_ 2566834942 LongJ1939: 1785 ECU\n" +
		" SG_ DTC : 16|32@1+ (1,0) [0|4294967295] \"\" ECU\n" +
		" SG_ HighSignal : 1544|64@1+ (1,0) [0|4294967295] \"\" ECU\n" +
		"BA_DEF_ BO_ \"VFrameFormat\" ENUM \"StandardCAN\",\"ExtendedCAN\",\"reserved\",\"J1939PG\";\n" +
		"BA_ \"VFrameFormat\" BO_ 2566834942 3;\n"

	database, err := Parse("long-j1939.dbc", strings.NewReader(source))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	long, ok := database.MessageByName("LongJ1939")
	if !ok {
		t.Fatal("LongJ1939 message was not resolved")
	}
	if long.Format != FrameFormatJ1939 || long.Length != 1785 || len(long.Signals) != 2 {
		t.Fatalf("LongJ1939 metadata = format %d length %d signals %d", long.Format, long.Length, len(long.Signals))
	}
	if _, ok := long.SignalByName("DTC"); !ok {
		t.Fatal("DTC signal was not resolved")
	}
	payload := make([]byte, 201)
	payload[2] = 0x78
	payload[3] = 0x56
	payload[4] = 0x34
	payload[5] = 0x12
	payload[193] = 0x10
	payload[194] = 0x32
	payload[195] = 0x54
	payload[196] = 0x76
	payload[197] = 0x98
	payload[198] = 0xba
	payload[199] = 0xdc
	payload[200] = 0xfe
	if value, err := long.DecodePayload(payload, "DTC"); err != nil || value != uint64(0x12345678) {
		t.Fatalf("DecodePayload DTC = %#v, %v", value, err)
	}
	if value, err := long.DecodePayload(payload, "HighSignal"); err != nil || value != uint64(0xfedcba9876543210) {
		t.Fatalf("DecodePayload HighSignal = %#v, %v", value, err)
	}
	if _, err := long.DecodePayload(payload[:100], "HighSignal"); !errors.Is(err, ErrFrameMismatch) {
		t.Fatalf("short DecodePayload error = %v", err)
	}
	if _, err := long.DecodePayload(make([]byte, 1786), "DTC"); !errors.Is(err, ErrFrameMismatch) {
		t.Fatalf("long DecodePayload error = %v", err)
	}
	if _, err := long.Encode(Values{"DTC": uint64(1)}); !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("LongJ1939 Encode error = %v", err)
	}
	if _, err := long.Decode(gocan.Frame{}, "DTC"); !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("LongJ1939 Decode error = %v", err)
	}
	frame := gocan.Frame{}
	if err := long.Patch(&frame, Values{"DTC": uint64(1)}); !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("LongJ1939 Patch error = %v", err)
	}
}

func TestEncodePayloadTransported(t *testing.T) {
	const source = `BU_: ECU
BO_ 2566834942 Long: 1800 ECU
 SG_ Selector M : 568|8@1+ (1,0) [0|255] "" ECU
 SG_ Intel m1 : 63|16@1+ (1,0) [0|65535] "" ECU
 SG_ Motorola m1 : 519|16@0- (0.5,-10) [-100|100] "" ECU
 SG_ Tail m2 : 14392|8@1+ (1,0) [0|255] "" ECU
BA_DEF_ BO_ "VFrameFormat" ENUM "StandardCAN","ExtendedCAN","reserved","J1939PG";
BA_ "VFrameFormat" BO_ 2566834942 3;
`
	db, err := Parse("transported.dbc", strings.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	message, _ := db.MessageByName("Long")
	values := Values{"Selector": uint64(1), "Intel": uint64(0xabcd), "Motorola": -11.0}
	payload, err := message.EncodePayload(values)
	want := make([]byte, 1800)
	// 0xabcd begins at bit 7 of byte 7. -11 encodes as signed raw -2.
	want[7], want[8], want[9] = 0x80, 0xe6, 0x55
	want[64], want[65], want[71] = 0xff, 0xfe, 1
	if err != nil || !bytes.Equal(payload, want) {
		t.Fatalf("EncodePayload = % x, %v; want % x", payload, err, want)
	}
	for name, expected := range values {
		if got, err := message.DecodePayload(payload, name); err != nil || got != expected {
			t.Fatalf("DecodePayload %s = %v, %v; want %v", name, got, err, expected)
		}
	}
	other, err := message.EncodePayload(Values{"Selector": uint64(2), "Tail": uint64(0xa5)})
	wantOther := make([]byte, 1800)
	wantOther[71], wantOther[1799] = 2, 0xa5
	if err != nil || !bytes.Equal(other, wantOther) {
		t.Fatalf("EncodePayload second branch = % x, %v; want % x", other, err, wantOther)
	}
	for _, test := range []struct {
		values Values
		err    error
	}{
		{Values{"Selector": uint64(1), "Intel": uint64(1)}, ErrMissingValue},
		{Values{"Selector": uint64(2), "Tail": uint64(1), "Intel": uint64(1)}, ErrInactiveSignal},
		{Values{"Unknown": uint64(1)}, ErrUnknownSignal},
		{Values{"Selector": uint64(2), "Tail": uint64(256)}, ErrInvalidValue},
		{Values{"Intel": uint64(1)}, ErrMissingValue},
	} {
		got, err := message.EncodePayload(test.values)
		if got != nil || !errors.Is(err, test.err) || test.err != ErrInactiveSignal && errors.Is(err, ErrInactiveSignal) {
			t.Fatalf("EncodePayload(%v) = % x, %v; want nil, %v only", test.values, got, err, test.err)
		}
	}
	if _, err := message.Encode(values); !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("Encode transported message error = %v", err)
	}
}

func assertDecoded(t *testing.T, message *Message, frame gocan.Frame, signal string, want any) {
	t.Helper()
	got, err := message.Decode(frame, signal)
	if err != nil {
		t.Fatalf("Decode %s: %v", signal, err)
	}
	gotFloat, gotIsFloat := got.(float64)
	wantFloat, wantIsFloat := want.(float64)
	if gotIsFloat && wantIsFloat && math.Abs(gotFloat-wantFloat) <= 1e-9 {
		return
	}
	if got != want {
		t.Fatalf("Decode %s = %#v, want %#v", signal, got, want)
	}
}
