package dbc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestParseCoreDatabase(t *testing.T) {
	db := parseFixture(t, "testdata/core.dbc")

	if db.Version != "1.0" || len(db.Nodes) != 3 || len(db.Messages) != 2 {
		t.Fatalf("unexpected database header: version=%q nodes=%d messages=%d", db.Version, len(db.Nodes), len(db.Messages))
	}

	status := db.Messages[0]
	if status.ID != 0x100 || status.Extended || status.Format != FrameFormatStandardCAN {
		t.Fatalf("unexpected Status identity: %#v", status)
	}
	if status.Attributes["GenMsgCycleTime"].Integer != 10 || status.Attributes["GenMsgSendType"].Text != "Cyclic" {
		t.Fatalf("unexpected Status scheduling attributes: %#v", status.Attributes)
	}
	if len(status.Transmitters) != 2 || status.Transmitters[0] != "ECU" || status.Transmitters[1] != "Logger" {
		t.Fatalf("unexpected Status transmitters: %v", status.Transmitters)
	}
	if len(status.Signals) != 4 || status.Signals[2].ByteOrder != BigEndian {
		t.Fatalf("unexpected Status signals: %#v", status.Signals)
	}
	ratio, ok := status.SignalByName("Ratio")
	if !ok {
		t.Fatal("Ratio signal was not resolved")
	}
	if ratio.ValueType != ValueTypeFloat32 {
		t.Fatalf("Ratio value type = %v, want float32", ratio.ValueType)
	}
	temperature, ok := status.SignalByName("Temperature")
	if !ok {
		t.Fatal("Temperature signal was not resolved")
	}
	if temperature.Attributes["SPN"].Integer != 171 {
		t.Fatalf("Temperature SPN = %v, want 171", temperature.Attributes["SPN"])
	}
	counter, ok := status.SignalByName("Counter")
	if !ok {
		t.Fatal("Counter signal was not resolved")
	}
	if len(counter.Values) != 2 || counter.Values[1].Label != "Running" {
		t.Fatalf("unexpected Counter choices: %v", counter.Values)
	}
	if _, ok := status.SignalByName("Missing"); ok {
		t.Fatal("unknown signal was resolved")
	}
	if len(status.SignalGroups) != 1 || len(status.SignalGroups[0].Signals) != 2 {
		t.Fatalf("unexpected signal groups: %v", status.SignalGroups)
	}

	fd := db.Messages[1]
	if fd.ID != 0x1abcde || !fd.Extended || fd.Format != FrameFormatExtendedCANFD {
		t.Fatalf("unexpected FastStatus metadata: %#v", fd)
	}
	if value := db.Attributes["BusType"]; value.Text != "CAN FD" {
		t.Fatalf("BusType = %#v, want CAN FD", value)
	}

	if db.Comment != "Core fixture" || db.Nodes[0].Comment != "Controller" ||
		status.Comment != "Status message" || temperature.Comment != "Scaled temperature" {
		t.Fatalf("unexpected comments: database=%q node=%q message=%q signal=%q",
			db.Comment, db.Nodes[0].Comment, status.Comment, temperature.Comment)
	}
	// cantools and canmatrix unescape only \", keeping other backslashes.
	if want := `Logged to C:\temp\new as "count"` + "\n" + `on \\logger`; counter.Comment != want {
		t.Fatalf("Counter comment = %q, want %q", counter.Comment, want)
	}
	if fd.Comment != "" || db.Nodes[1].Comment != "" {
		t.Fatalf("uncommented objects gained comments: %q, %q", fd.Comment, db.Nodes[1].Comment)
	}
}

func TestParseMultiplexingAndJ1939(t *testing.T) {
	db := parseFixture(t, "testdata/multiplex_j1939.dbc")

	mux := db.Messages[0]
	assertMux := func(name, selector string, first, last uint64) {
		t.Helper()
		signal, ok := mux.SignalByName(name)
		if !ok {
			t.Fatalf("signal %q was not resolved", name)
		}
		condition := signal.Multiplex
		if condition == nil || condition.Selector != selector || len(condition.Ranges) != 1 ||
			condition.Ranges[0] != (MultiplexRange{First: first, Last: last}) {
			t.Fatalf("unexpected multiplex condition for %s: %#v", name, condition)
		}
	}
	rootA, ok := mux.SignalByName("RootA")
	if !ok {
		t.Fatal("RootA signal was not resolved")
	}
	if !rootA.IsMultiplexer || rootA.Multiplex != nil {
		t.Fatalf("RootA is not an unconditional multiplexer: %#v", rootA)
	}
	childSelector, ok := mux.SignalByName("ChildSelector")
	if !ok {
		t.Fatal("ChildSelector signal was not resolved")
	}
	if !childSelector.IsMultiplexer {
		t.Fatalf("ChildSelector is not a multiplexer: %#v", childSelector)
	}
	assertMux("ChildSelector", "RootA", 2, 2)
	assertMux("Leaf", "ChildSelector", 3, 5)
	assertMux("Other", "RootB", 7, 9)

	j1939 := db.Messages[1]
	if j1939.Format != FrameFormatJ1939 || j1939.ID != 0x18feee80 || !j1939.Extended {
		t.Fatalf("message was not resolved as J1939: %#v", j1939)
	}
	coolant, ok := j1939.SignalByName("Coolant")
	if !ok {
		t.Fatal("Coolant signal was not resolved")
	}
	if coolant.Attributes["SPN"].Integer != 110 {
		t.Fatalf("Coolant SPN = %v, want 110", coolant.Attributes["SPN"])
	}
}

func TestDropsDanglingRecordsWithDiagnostics(t *testing.T) {
	source := "BU_: ECU\n" +
		"BO_ 3221225472 VECTOR__INDEPENDENT_SIG_MSG: 0 Vector__XXX\n" +
		" SG_ Orphan : 0|8@1+ (1,0) [0|0] \"\" Vector__XXX\n" +
		"BO_ 256 Status: 8 ECU\n" +
		" SG_ Counter : 0|8@1+ (1,0) [0|255] \"\" ECU\n" +
		"CM_ SG_ 512 Missing \"stale comment\";\n" +
		"CM_ EV_ Ignition \"environment comment\";\n" +
		"CM_ SG_ 3221225472 Orphan \"orphan comment\";\n" +
		"CM_ BO_ 256 \"first comment\";\n" +
		"CM_ BO_ 256 \"replacement comment\";\n" +
		"VAL_ 3221225472 Orphan 0 \"Off\";\n" +
		"BO_TX_BU_ 512 : ECU;\n"

	db, err := Parse("dangling.dbc", strings.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(db.Messages) != 1 || db.Messages[0].Name != "Status" {
		t.Fatalf("unexpected messages: %#v", db.Messages)
	}
	// cantools and canmatrix both keep the last of repeated comments.
	if db.Messages[0].Comment != "replacement comment" {
		t.Fatalf("Status comment = %q, want the later comment", db.Messages[0].Comment)
	}
	var lines []int
	for _, diagnostic := range db.Diagnostics {
		lines = append(lines, diagnostic.Position.Line)
	}
	slices.Sort(lines)
	if want := []int{2, 6, 7, 10, 12}; !slices.Equal(lines, want) {
		t.Fatalf("diagnostic lines = %v, want %v: %#v", lines, want, db.Diagnostics)
	}
}

func TestDeepMultiplexRoundTrip(t *testing.T) {
	// Declare children before parents. Leaf and Alt share a byte but
	// diverge at the root, 32 selectors above Leaf.
	var src strings.Builder
	src.WriteString("BO_ 1 Deep: 8 ECU\n SG_ Leaf m0 : 40|8@1+ (1,0) [0|0] \"\" ECU\n SG_ Alt m2 : 40|8@1+ (1,0) [0|0] \"\" ECU\n")
	values := Values{"Leaf": 42, "S0": 1}
	for i := 31; i > 0; i-- {
		fmt.Fprintf(&src, " SG_ S%d m0M : %d|1@1+ (1,0) [0|0] \"\" ECU\n", i, i+1)
		values[fmt.Sprintf("S%d", i)] = 0
	}
	src.WriteString(" SG_ S0 M : 0|2@1+ (1,0) [0|0] \"\" ECU\n")
	for i := 2; i <= 31; i++ {
		fmt.Fprintf(&src, "SG_MUL_VAL_ 1 S%d S%d 0-0;\n", i, i-1)
	}
	src.WriteString("SG_MUL_VAL_ 1 S1 S0 0-1;\nSG_MUL_VAL_ 1 Leaf S31 0-0;\nSG_MUL_VAL_ 1 Alt S0 2-3;\n")
	db, err := Parse("deep.dbc", strings.NewReader(src.String()))
	if err != nil {
		t.Fatal(err)
	}
	m := &db.Messages[0]
	frame, err := m.Encode(values)
	if err != nil || frame.Data[5] != 42 {
		t.Fatalf("deep encode = %v, %v", frame, err)
	}
	assertDecoded(t, m, frame, "Leaf", uint64(42))
	if err := m.Patch(&frame, Values{"S0": 2, "Alt": 99}); err != nil {
		t.Fatal(err)
	}
	assertDecoded(t, m, frame, "Alt", uint64(99))
	if _, err := m.DecodePayload(frame.Data[:1], "Leaf"); !errors.Is(err, ErrInactiveSignal) {
		t.Fatalf("inactive leaf: %v", err)
	}

	// A shared endpoint makes both branches active at S0=1.
	conflict := strings.Replace(src.String(), "Alt S0 2-3", "Alt S0 1-3", 1)
	db, err = Parse("overlap.dbc", strings.NewReader(conflict))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Messages[0].Encode(values); !errors.Is(err, ErrUnsupportedMessage) {
		t.Fatalf("overlap: %v", err)
	}
	if _, err := Parse("cycle.dbc", strings.NewReader(src.String()+"SG_MUL_VAL_ 1 S0 S31 0-0;\n")); err == nil {
		t.Fatal("accepted a multiplexer cycle")
	}
}

func TestRejectsStructurallyUnsafeDatabases(t *testing.T) {
	tests := map[string]string{
		"orphan signal":        "SG_ Value : 0|8@1+ (1,0) [0|1] \"\" ECU\n",
		"legacy signal type":   "SGTYPE_ Old : 8@1+ (1,0) [0|1] \"\" 0;\n",
		"oversize CAN message": "BO_ 1 Oversize: 65 ECU\n",
		"ambiguous simple multiplexing": "BU_: ECU\n" +
			"BO_ 1 Ambiguous: 8 ECU\n" +
			" SG_ A M : 0|8@1+ (1,0) [0|0] \"\" ECU\n" +
			" SG_ B M : 8|8@1+ (1,0) [0|0] \"\" ECU\n" +
			" SG_ Value m1 : 16|8@1+ (1,0) [0|0] \"\" ECU\n",
	}

	for name, source := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(name+".dbc", strings.NewReader(source))
			if err == nil {
				t.Fatal("Parse() succeeded, want an error")
			}
			var parseErr *Error
			if !errors.As(err, &parseErr) || parseErr.Position.Line == 0 {
				t.Fatalf("Parse() error lacks source position: %v", err)
			}
		})
	}
}

func parseFixture(t *testing.T, path string) *Database {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := Parse(path, bytes.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	return db
}
