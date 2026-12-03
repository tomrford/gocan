package mf4

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tomrford/gocan"
)

const (
	defaultMaxDataBytes       = 512 << 20
	defaultMaxAttachmentBytes = 64 << 20
	defaultMaxDiagnostics     = 1024

	channelGroupVLSD = 1 << 0
)

// Diagnostic reports a non-fatal issue encountered while reading an MF4 file,
// such as a skipped decoded-channel group, unsupported attachment, or malformed record.
type Diagnostic struct {
	Offset  int64
	Message string
}

// BusInfo describes a CAN bus observed in an MF4 file.
type BusInfo struct {
	ID   gocan.BusID
	Name string
}

// ReadOptions configures Read and Load. The zero value uses safe defaults.
type ReadOptions struct {
	// BaseTime anchors relative timestamps when the MF4 header carries a zero
	// start time. The zero value defaults to the Unix epoch (1970-01-01T00:00:00Z).
	BaseTime time.Time
	// Location interprets MDF 4 local-time headers that do not include explicit
	// timezone offsets. Nil defaults to time.Local.
	Location *time.Location
	// MaxDataBytes bounds total materialized/decompressed metadata, data, and
	// VLSD bytes across the file. Zero defaults to 512 MiB.
	MaxDataBytes int64
	// MaxAttachmentBytes bounds the cumulative uncompressed size of retained
	// embedded DBC attachments. Zero defaults to 64 MiB.
	MaxAttachmentBytes int64
	// MaxRecords bounds total emitted frames and events. Zero means unlimited.
	MaxRecords int64
	// MaxDiagnostics bounds retained Diagnostic entries. Zero defaults to 1024;
	// negative retains none while still counting DroppedDiagnostics.
	MaxDiagnostics int
}

// Metadata describes file-level properties and diagnostics from reading an MF4 file.
type Metadata struct {
	// StartTime is the measurement start time in UTC from the HD block, or the
	// effective BaseTime when HasStartTime is false.
	StartTime time.Time
	// HasStartTime reports whether the MF4 header carried a non-zero start time.
	HasStartTime bool
	// Buses lists distinct CAN buses observed in metadata or records, sorted by ID.
	Buses []BusInfo
	// Databases contains materialized embedded DBC attachments. Bus is 0 when
	// an attachment is not linked to a specific CAN bus.
	Databases []Database
	// ToolName and ToolVersion come from the first FHcomment XML block, if present.
	ToolName    string
	ToolVersion string
	// Comment and Properties come from the HDcomment XML block, if present.
	Comment    string
	Properties map[string]string
	// Diagnostics records non-fatal parse warnings and skipped items.
	Diagnostics []Diagnostic
	// DroppedDiagnostics counts diagnostics omitted due to MaxDiagnostics.
	DroppedDiagnostics int
}

// Load reads raw CAN/CAN FD bus logging records from an MDF 4 file into a new Capture.
func Load(input io.ReaderAt, size int64, opts ReadOptions) (*gocan.Capture, Metadata, error) {
	capture := gocan.NewCapture()
	meta, err := Read(input, size, capture.RecordWriter(), opts)
	if err != nil {
		return nil, meta, err
	}
	return capture, meta, nil
}

// Read streams raw CAN/CAN FD bus logging frames and event markers from an
// MDF 4 file into dst in chronological order across data groups, channel groups,
// and event markers.
//
// Non-CAN (decoded measurement) channel groups, external or oversized DBC
// attachments, ARXML attachments, and individual malformed records are recorded
// as Diagnostics rather than failing the read.
func Read(input io.ReaderAt, size int64, dst gocan.RecordWriter, opts ReadOptions) (Metadata, error) {
	if input == nil {
		return Metadata{}, errors.New("mf4: reader requires an input")
	}
	if size < 0 {
		return Metadata{}, errors.New("mf4: size must not be negative")
	}
	if dst == nil {
		return Metadata{}, errors.New("mf4: reader requires a destination writer")
	}

	baseTime := opts.BaseTime.UTC()
	if opts.BaseTime.IsZero() {
		baseTime = time.Unix(0, 0).UTC()
	}
	if !validTime(baseTime) {
		return Metadata{}, fmt.Errorf("mf4: base time %s is outside the supported nanosecond range", opts.BaseTime)
	}
	loc := opts.Location
	if loc == nil {
		loc = time.Local
	}
	maxData := opts.MaxDataBytes
	if maxData <= 0 {
		maxData = defaultMaxDataBytes
	}
	maxAtt := opts.MaxAttachmentBytes
	if maxAtt <= 0 {
		maxAtt = defaultMaxAttachmentBytes
	}
	maxDiag := opts.MaxDiagnostics
	if maxDiag == 0 {
		maxDiag = defaultMaxDiagnostics
	} else if maxDiag < 0 {
		maxDiag = 0
	}

	r := &mf4Reader{
		dst:            dst,
		baseTime:       baseTime,
		maxRecords:     opts.MaxRecords,
		maxDiagnostics: maxDiag,
		busNames:       make(map[gocan.BusID]string),
		busesSeen:      make(map[gocan.BusID]struct{}),
		attBuses:       make(map[uint64][]gocan.BusID),
	}

	br := &blockReader{
		r:         input,
		size:      size,
		budget:    maxData,
		textCache: make(map[uint64]cachedText),
		siCache:   make(map[uint64]mdfSourceInfo),
		ccCache:   make(map[uint64]mdfConversion),
	}

	idx, err := br.parseIndex(maxAtt, r.addDiagnostic)
	if err != nil {
		return r.metadata(nil), err
	}

	r.startTime, r.hasStart = resolveHeaderStartTime(idx, baseTime, loc)

	// Build plans for all data groups and collect chronological per-CG streams.
	var streams []recordStream
	for dgIdx := range idx.dataGroups {
		dg := &idx.dataGroups[dgIdx]
		plans := make([]*rawPlan, len(dg.groups))
		vlsdCGAddrs := make(map[uint64]int)
		for cgIdx := range dg.groups {
			if dg.groups[cgIdx].flags&channelGroupVLSD != 0 {
				vlsdCGAddrs[dg.groups[cgIdx].address] = cgIdx
			}
		}

		hasCAN := false
		for cgIdx := range dg.groups {
			cg := &dg.groups[cgIdx]
			if cg.flags&channelGroupVLSD != 0 {
				continue
			}
			plan, kind := buildRawPlan(cg)
			switch kind {
			case groupKindCAN:
				if plan.dataBytes != nil && plan.dataBytes.channelType == 1 {
					if _, isSiblingCG := vlsdCGAddrs[plan.dataBytes.dataAddr]; isSiblingCG {
						plan.vlsdCGAddr = plan.dataBytes.dataAddr
					} else {
						vlsd, err := br.collectData(plan.dataBytes.dataAddr)
						if err != nil {
							return r.metadata(idx), err
						}
						plan.vlsdData = vlsd
					}
				}
				r.registerPlanMetadata(plan)
				plans[cgIdx] = plan
				hasCAN = true
			case groupKindOverload:
				// CAN_OverloadFrame has no Capture representation; ignore quietly.
			case groupKindDecoded:
				name := cg.name
				if name == "" {
					name = fmt.Sprintf("group %d", cgIdx+1)
				}
				r.addDiagnostic(int64(cg.address), "channel group %q contains decoded non-bus-logging channels (skipped)", name)
			}
		}
		if !hasCAN || dg.dataAddr == 0 {
			continue
		}
		data, err := br.collectData(dg.dataAddr)
		if err != nil {
			return r.metadata(idx), err
		}
		dgStreams, err := buildDGStreams(r, br, dg, plans, data)
		if err != nil {
			return r.metadata(idx), err
		}
		streams = append(streams, dgStreams...)
	}

	// Parse EV markers into Capture events and add as a chronological stream.
	evList := r.parseMarkerEvents(idx.events)
	if len(evList) > 0 {
		slices.SortStableFunc(evList, func(a, b gocan.Event) int {
			return a.Timestamp.Compare(b.Timestamp)
		})
		streams = append(streams, &eventSliceCursor{events: evList})
	}

	// K-way merge across all streams in ascending timestamp order.
	for len(streams) > 0 {
		best := 0
		bestTS := streams[0].peekTimestamp()
		for i := 1; i < len(streams); i++ {
			if ts := streams[i].peekTimestamp(); ts < bestTS {
				best = i
				bestTS = ts
			}
		}
		rec := streams[best].current()
		if err := r.emit(rec); err != nil {
			return r.metadata(idx), err
		}
		if err := streams[best].advance(); err != nil {
			return r.metadata(idx), err
		}
		if !streams[best].valid() {
			streams = slices.Delete(streams, best, best+1)
		}
	}

	return r.metadata(idx), nil
}

func resolveHeaderStartTime(idx *mdfIndex, baseTime time.Time, loc *time.Location) (time.Time, bool) {
	if idx.startTimeNs == 0 || idx.startTimeNs > uint64(math.MaxInt64) {
		return baseTime, false
	}
	ns := int64(idx.startTimeNs)
	if idx.timeFlags&hdTimeFlagLocal != 0 {
		if idx.timeFlags&hdTimeFlagOffsetValid != 0 {
			offsetNs := int64(int32(idx.tzOffsetMin)+int32(idx.dstOffsetMin)) * 60 * 1_000_000_000
			if offsetNs > 0 && ns < offsetNs {
				return baseTime, false
			}
			if offsetNs < 0 && ns > math.MaxInt64+offsetNs {
				return baseTime, false
			}
			t := time.Unix(0, ns-offsetNs).UTC()
			if validTime(t) {
				return t, true
			}
			return baseTime, false
		}
		// Local wall-clock time without explicit timezone offsets: resolve in loc.
		wall := time.Unix(0, ns).UTC()
		t := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), loc).UTC()
		if validTime(t) {
			return t, true
		}
		return baseTime, false
	}
	t := time.Unix(0, ns).UTC()
	if validTime(t) {
		return t, true
	}
	return baseTime, false
}

type mf4Reader struct {
	dst        gocan.RecordWriter
	baseTime   time.Time
	startTime  time.Time
	hasStart   bool
	records    int64
	maxRecords int64

	busNames       map[gocan.BusID]string
	busesSeen      map[gocan.BusID]struct{}
	attBuses       map[uint64][]gocan.BusID
	mappedZeroBus  bool
	maxDiagnostics int
	diagnostics    []Diagnostic
	droppedDiags   int
}

func (r *mf4Reader) addDiagnostic(offset int64, format string, args ...any) {
	if len(r.diagnostics) < r.maxDiagnostics {
		msg := fmt.Sprintf(format, args...)
		const maxDiagMsgBytes = 512
		if len(msg) > maxDiagMsgBytes {
			msg = msg[:maxDiagMsgBytes] + "..."
		}
		r.diagnostics = append(r.diagnostics, Diagnostic{
			Offset:  offset,
			Message: msg,
		})
	} else {
		r.droppedDiags++
	}
}

func (r *mf4Reader) emit(rec emittedRecord) error {
	if r.maxRecords > 0 && r.records >= r.maxRecords {
		return fmt.Errorf("%w: record count exceeds %d", ErrLimitExceeded, r.maxRecords)
	}
	r.records++
	if rec.isEvent {
		if err := r.dst.WriteEvent(rec.event); err != nil {
			return err
		}
		r.busesSeen[rec.event.Bus] = struct{}{}
		return nil
	}
	if err := r.dst.WriteFrame(rec.frame); err != nil {
		return err
	}
	r.busesSeen[rec.frame.Bus] = struct{}{}
	return nil
}

func (r *mf4Reader) registerPlanMetadata(plan *rawPlan) {
	if plan.defaultBus != 0 {
		if plan.busDisplayName != "" {
			if _, exists := r.busNames[plan.defaultBus]; !exists {
				r.busNames[plan.defaultBus] = plan.busDisplayName
			}
		}
		for _, attAddr := range plan.attachments {
			if !slices.Contains(r.attBuses[attAddr], plan.defaultBus) {
				r.attBuses[attAddr] = append(r.attBuses[attAddr], plan.defaultBus)
			}
		}
	}
}

func (r *mf4Reader) metadata(idx *mdfIndex) Metadata {
	meta := Metadata{
		StartTime:          r.startTime,
		HasStartTime:       r.hasStart,
		Diagnostics:        r.diagnostics,
		DroppedDiagnostics: r.droppedDiags,
	}
	if idx != nil {
		meta.ToolName = idx.toolName
		meta.ToolVersion = idx.toolVersion
		meta.Comment = idx.comment
		meta.Properties = idx.properties
		for _, att := range idx.attachments {
			if att.data == nil {
				continue
			}
			name := displayAttachmentName(att.name, "embedded.dbc")
			buses := r.attBuses[att.address]
			if len(buses) == 0 {
				meta.Databases = append(meta.Databases, Database{
					Bus:  0,
					Name: name,
					Data: att.data,
				})
			} else {
				slices.Sort(buses)
				for _, bus := range buses {
					meta.Databases = append(meta.Databases, Database{
						Bus:  bus,
						Name: name,
						Data: att.data,
					})
				}
			}
		}
	}

	busIDs := make([]gocan.BusID, 0, len(r.busesSeen))
	for id := range r.busesSeen {
		busIDs = append(busIDs, id)
	}
	slices.Sort(busIDs)
	if len(busIDs) > 0 {
		meta.Buses = make([]BusInfo, len(busIDs))
		for i, id := range busIDs {
			meta.Buses[i] = BusInfo{
				ID:   id,
				Name: r.busNames[id],
			}
		}
	}
	return meta
}

type groupKind uint8

const (
	groupKindIgnored groupKind = iota
	groupKindCAN
	groupKindOverload
	groupKindDecoded
)

type rawFrameKind uint8

const (
	rawFrameData rawFrameKind = iota + 1
	rawFrameRemote
	rawFrameError
)

type rawPlan struct {
	kind           rawFrameKind
	time           *mdfChannel
	id             *mdfChannel
	ide            *mdfChannel
	dlc            *mdfChannel
	dataLength     *mdfChannel
	dataBytes      *mdfChannel
	edl            *mdfChannel
	brs            *mdfChannel
	esi            *mdfChannel
	bus            *mdfChannel
	direction      *mdfChannel
	vlsdCGAddr     uint64
	vlsdData       []byte
	defaultBus     gocan.BusID
	busDisplayName string
	attachments    []uint64
}

func buildRawPlan(cg *mdfChannelGroup) (*rawPlan, groupKind) {
	isBusEvent := cg.flags&channelGroupBusEvent != 0 || cg.source.isCAN()
	var composite *mdfChannel
	var kind rawFrameKind
	var prefix string

	for i := range cg.channels {
		ch := &cg.channels[i]
		if ch.source.isCAN() {
			isBusEvent = true
		}
		switch ch.name {
		case "CAN_DataFrame":
			composite = ch
			kind = rawFrameData
			prefix = "CAN_DataFrame"
		case "CAN_RemoteFrame":
			composite = ch
			kind = rawFrameRemote
			prefix = "CAN_RemoteFrame"
		case "CAN_ErrorFrame":
			composite = ch
			kind = rawFrameError
			prefix = "CAN_ErrorFrame"
		case "CAN_OverloadFrame":
			if isBusEvent || ch.source.isCAN() {
				return nil, groupKindOverload
			}
		}
	}

	if !isBusEvent || composite == nil {
		if hasDecodedNumericChannels(cg) {
			return nil, groupKindDecoded
		}
		return nil, groupKindIgnored
	}

	timeCh := findTimeMaster(cg)
	if timeCh == nil {
		return nil, groupKindIgnored
	}

	sep := string(cg.pathSep)
	findMember := func(member string) *mdfChannel {
		want1 := prefix + sep + member
		want2 := prefix + "." + member
		for i := range cg.channels {
			name := cg.channels[i].name
			if name == want1 || name == want2 {
				return &cg.channels[i]
			}
		}
		return nil
	}

	plan := &rawPlan{
		kind:       kind,
		time:       timeCh,
		id:         findMember("ID"),
		ide:        findMember("IDE"),
		dlc:        findMember("DLC"),
		dataLength: findMember("DataLength"),
		dataBytes:  findMember("DataBytes"),
		edl:        findMember("EDL"),
		brs:        findMember("BRS"),
		esi:        findMember("ESI"),
		bus:        findMember("BusChannel"),
		direction:  findMember("Dir"),
	}

	if kind != rawFrameError && (plan.id == nil || (plan.dlc == nil && plan.dataLength == nil)) {
		return nil, groupKindIgnored
	}

	// Extract bus ID and display name from SI blocks (prefer composite CN source,
	// falling back to CG source).
	for _, si := range []mdfSourceInfo{composite.source, cg.source} {
		if bus, ok := parseCANBusPath(si.path); ok {
			plan.defaultBus = bus
			if si.name != "" && si.name != si.path {
				plan.busDisplayName = si.name
			}
			break
		}
	}
	for i := range cg.channels {
		plan.attachments = append(plan.attachments, cg.channels[i].attachments...)
	}

	return plan, groupKindCAN
}

func findTimeMaster(cg *mdfChannelGroup) *mdfChannel {
	for i := range cg.channels {
		ch := &cg.channels[i]
		if (ch.channelType == 2 || ch.channelType == 3) && ch.syncType == 1 {
			if ch.channelType == 3 || isNumericChannel(ch) {
				return ch
			}
		}
	}
	return nil
}

func hasDecodedNumericChannels(cg *mdfChannelGroup) bool {
	if findTimeMaster(cg) == nil {
		return false
	}
	for i := range cg.channels {
		ch := &cg.channels[i]
		if ch.channelType == 0 && ch.name != "" && isNumericChannel(ch) {
			return true
		}
	}
	return false
}

func isNumericChannel(ch *mdfChannel) bool {
	if ch.dataType > 5 || ch.bitCount == 0 || uint32(ch.bitOffset)+ch.bitCount > 64 {
		return false
	}
	if ch.dataType >= 4 && ch.bitCount != 32 && ch.bitCount != 64 {
		return false
	}
	return true
}

func parseCANBusPath(pathText string) (gocan.BusID, bool) {
	rest, ok := strings.CutPrefix(pathText, "CAN")
	if !ok || rest == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(rest, 10, 16)
	if err != nil || v == 0 {
		return 0, false
	}
	return gocan.BusID(v), true
}

type emittedRecord struct {
	ts      int64
	isEvent bool
	frame   gocan.FrameEvent
	event   gocan.Event
}

type recordStream interface {
	valid() bool
	peekTimestamp() int64
	current() emittedRecord
	advance() error
}

type eventSliceCursor struct {
	events []gocan.Event
	idx    int
}

func (c *eventSliceCursor) valid() bool { return c.idx < len(c.events) }
func (c *eventSliceCursor) peekTimestamp() int64 {
	return c.events[c.idx].Timestamp.UnixNano()
}
func (c *eventSliceCursor) current() emittedRecord {
	ev := c.events[c.idx]
	return emittedRecord{ts: ev.Timestamp.UnixNano(), isEvent: true, event: ev}
}
func (c *eventSliceCursor) advance() error {
	c.idx++
	return nil
}

// buildDGStreams partitions a DataGroup into one chronological recordStream per
// CAN ChannelGroup and materializes any sibling VLSD ChannelGroups (flags&1).
func buildDGStreams(
	r *mf4Reader,
	br *blockReader,
	dg *mdfDataGroup,
	plans []*rawPlan,
	data []byte,
) ([]recordStream, error) {
	switch dg.recordIDSize {
	case 0:
		if len(dg.groups) != 1 {
			return nil, fmt.Errorf("%w: DG at offset %d has %d groups with record_id_size 0", ErrInvalidFormat, dg.address, len(dg.groups))
		}
		if plans[0] == nil {
			return nil, nil
		}
		cg := &dg.groups[0]
		recSize := uint64(cg.sampleSize) + uint64(cg.invalidationSize)
		if recSize == 0 {
			return nil, nil
		}
		if recSize > uint64(math.MaxInt) {
			return nil, fmt.Errorf("%w: record size %d exceeds platform capacity", ErrInvalidFormat, recSize)
		}
		stream, err := newSortedOrReorderedCGStream(r, br, cg, plans[0], data, int(recSize))
		if err != nil {
			return nil, err
		}
		if stream == nil {
			return nil, nil
		}
		return []recordStream{stream}, nil

	case 1, 2, 4, 8:
		byRecordID := make(map[uint64]int, len(dg.groups))
		for i := range dg.groups {
			byRecordID[dg.groups[i].recordID] = i
		}
		offsetsByCG := make([][]int, len(dg.groups))
		vlsdByCGAddr := make(map[uint64][]byte)

		idSize := uint64(dg.recordIDSize)
		dataLen := uint64(len(data))
		var pos uint64
		for pos < dataLen {
			if idSize > dataLen-pos {
				r.addDiagnostic(int64(dg.address), "truncated record ID at data offset %d", pos)
				break
			}
			var recID uint64
			for i := range int(idSize) {
				recID |= uint64(data[int(pos)+i]) << (i * 8)
			}
			pos += idSize
			groupIdx, ok := byRecordID[recID]
			if !ok {
				return nil, fmt.Errorf("%w: unknown record ID %d in DG at offset %d", ErrInvalidFormat, recID, dg.address)
			}
			cg := &dg.groups[groupIdx]
			if cg.flags&channelGroupVLSD != 0 {
				if dataLen-pos < 4 {
					r.addDiagnostic(int64(cg.address), "truncated VLSD length at data offset %d", pos)
					break
				}
				vlen := uint64(binary.LittleEndian.Uint32(data[int(pos) : int(pos)+4]))
				if vlen > dataLen-pos-4 {
					r.addDiagnostic(int64(cg.address), "truncated VLSD payload at data offset %d", pos)
					break
				}
				chunkLen := 4 + vlen
				if err := br.chargeBudget(chunkLen); err != nil {
					return nil, err
				}
				vlsdByCGAddr[cg.address] = append(vlsdByCGAddr[cg.address], data[int(pos):int(pos+chunkLen)]...)
				pos += chunkLen
				continue
			}

			recSize := uint64(cg.sampleSize) + uint64(cg.invalidationSize)
			if recSize == 0 {
				break
			}
			if recSize > dataLen-pos {
				r.addDiagnostic(int64(cg.address), "truncated record in group %q at data offset %d", cg.name, pos)
				break
			}
			if plans[groupIdx] != nil {
				if err := br.chargeBudget(8); err != nil {
					return nil, err
				}
				offsetsByCG[groupIdx] = append(offsetsByCG[groupIdx], int(pos))
			}
			pos += recSize
		}

		// Bind sibling VLSD channel-group buffers to CAN plans referencing them.
		for i, plan := range plans {
			if plan != nil && plan.vlsdCGAddr != 0 {
				plan.vlsdData = vlsdByCGAddr[plan.vlsdCGAddr]
				plans[i] = plan
			}
		}

		var streams []recordStream
		for cgIdx, plan := range plans {
			if plan == nil || len(offsetsByCG[cgIdx]) == 0 {
				continue
			}
			cg := &dg.groups[cgIdx]
			recSize := int(uint64(cg.sampleSize) + uint64(cg.invalidationSize))
			s, err := newIndexedOrReorderedCGStream(r, br, cg, plan, data, offsetsByCG[cgIdx], recSize)
			if err != nil {
				return nil, err
			}
			if s != nil {
				streams = append(streams, s)
			}
		}
		return streams, nil

	default:
		return nil, fmt.Errorf("%w: unsupported record ID size %d at DG offset %d", ErrInvalidFormat, dg.recordIDSize, dg.address)
	}
}

type cgTimedOffset struct {
	offset int
	cycle  uint64
	ts     int64
}

func (r *mf4Reader) peekRecordTimestamp(cg *mdfChannelGroup, plan *rawPlan, record []byte, cycleIdx uint64) (int64, bool) {
	if uint64(cg.sampleSize) > uint64(len(record)) {
		return 0, false
	}
	sample := record[:int(cg.sampleSize)]
	if plan.time.channelType != 3 && !channelIsValid(record, cg, plan.time) {
		return 0, false
	}
	var timeSec float64
	var ok bool
	if plan.time.channelType == 3 {
		timeSec, ok = plan.time.conversion.apply(float64(cycleIdx))
	} else {
		timeSec, ok = decodePhysical(sample, plan.time)
	}
	if !ok {
		return 0, false
	}
	offsetNs, ok := secondsToNs(timeSec)
	if !ok {
		return 0, false
	}
	tsNs := r.startTime.UnixNano()
	if offsetNs > math.MaxInt64-tsNs {
		return 0, false
	}
	return tsNs + offsetNs, true
}

func newSortedOrReorderedCGStream(
	r *mf4Reader,
	br *blockReader,
	cg *mdfChannelGroup,
	plan *rawPlan,
	data []byte,
	recSize int,
) (recordStream, error) {
	// Fast check: verify whether timestamps are already non-decreasing without allocating.
	var prevTS int64
	hasPrev := false
	outOfOrder := false
	var count uint64
	for pos := 0; len(data)-pos >= recSize; pos += recSize {
		if cg.cycles > 0 && count >= cg.cycles {
			break
		}
		if ts, ok := r.peekRecordTimestamp(cg, plan, data[pos:pos+recSize], count); ok {
			if hasPrev && ts < prevTS {
				outOfOrder = true
				break
			}
			prevTS = ts
			hasPrev = true
		}
		count++
	}
	if !outOfOrder {
		s := &sortedCGStream{
			reader:  r,
			cg:      cg,
			plan:    plan,
			data:    data,
			recSize: recSize,
		}
		if err := s.advance(); err != nil {
			return nil, err
		}
		if !s.hasNext {
			return nil, nil
		}
		return s, nil
	}

	// Out-of-order records within a single CG: collect timed offsets and stable-sort.
	var entries []cgTimedOffset
	var cycle uint64
	pos := 0
	for ; len(data)-pos >= recSize; pos += recSize {
		if cg.cycles > 0 && cycle >= cg.cycles {
			break
		}
		if err := br.chargeBudget(24); err != nil {
			return nil, err
		}
		ts, ok := r.peekRecordTimestamp(cg, plan, data[pos:pos+recSize], cycle)
		if !ok {
			ts = math.MaxInt64
		}
		entries = append(entries, cgTimedOffset{offset: pos, cycle: cycle, ts: ts})
		cycle++
	}
	if pos < len(data) && (cg.cycles == 0 || cycle < cg.cycles) {
		r.addDiagnostic(int64(cg.address), "truncated record in group %q at data offset %d", cg.name, pos)
	}
	slices.SortStableFunc(entries, func(a, b cgTimedOffset) int {
		return cmp.Compare(a.ts, b.ts)
	})
	s := &reorderedCGStream{
		reader:  r,
		cg:      cg,
		plan:    plan,
		data:    data,
		entries: entries,
		recSize: recSize,
	}
	if err := s.advance(); err != nil {
		return nil, err
	}
	if !s.hasNext {
		return nil, nil
	}
	return s, nil
}

func newIndexedOrReorderedCGStream(
	r *mf4Reader,
	br *blockReader,
	cg *mdfChannelGroup,
	plan *rawPlan,
	data []byte,
	offsets []int,
	recSize int,
) (recordStream, error) {
	var prevTS int64
	hasPrev := false
	outOfOrder := false
	for i, off := range offsets {
		if ts, ok := r.peekRecordTimestamp(cg, plan, data[off:off+recSize], uint64(i)); ok {
			if hasPrev && ts < prevTS {
				outOfOrder = true
				break
			}
			prevTS = ts
			hasPrev = true
		}
	}
	if !outOfOrder {
		s := &indexedCGStream{
			reader:  r,
			cg:      cg,
			plan:    plan,
			data:    data,
			offsets: offsets,
			recSize: recSize,
		}
		if err := s.advance(); err != nil {
			return nil, err
		}
		if !s.hasNext {
			return nil, nil
		}
		return s, nil
	}

	if err := br.chargeBudget(uint64(len(offsets)) * 24); err != nil {
		return nil, err
	}
	entries := make([]cgTimedOffset, len(offsets))
	for i, off := range offsets {
		ts, ok := r.peekRecordTimestamp(cg, plan, data[off:off+recSize], uint64(i))
		if !ok {
			ts = math.MaxInt64
		}
		entries[i] = cgTimedOffset{offset: off, cycle: uint64(i), ts: ts}
	}
	slices.SortStableFunc(entries, func(a, b cgTimedOffset) int {
		return cmp.Compare(a.ts, b.ts)
	})
	s := &reorderedCGStream{
		reader:  r,
		cg:      cg,
		plan:    plan,
		data:    data,
		entries: entries,
		recSize: recSize,
	}
	if err := s.advance(); err != nil {
		return nil, err
	}
	if !s.hasNext {
		return nil, nil
	}
	return s, nil
}

type reorderedCGStream struct {
	reader  *mf4Reader
	cg      *mdfChannelGroup
	plan    *rawPlan
	data    []byte
	entries []cgTimedOffset
	recSize int
	idx     int
	hasNext bool
	cur     emittedRecord
}

func (s *reorderedCGStream) valid() bool            { return s.hasNext }
func (s *reorderedCGStream) peekTimestamp() int64   { return s.cur.ts }
func (s *reorderedCGStream) current() emittedRecord { return s.cur }

func (s *reorderedCGStream) advance() error {
	s.hasNext = false
	for s.idx < len(s.entries) {
		e := s.entries[s.idx]
		s.idx++
		record := s.data[e.offset : e.offset+s.recSize]
		rec, ok := s.reader.decodeRecord(s.cg, s.plan, record, e.cycle)
		if !ok {
			continue
		}
		s.cur = rec
		s.hasNext = true
		return nil
	}
	return nil
}

type sortedCGStream struct {
	reader  *mf4Reader
	cg      *mdfChannelGroup
	plan    *rawPlan
	data    []byte
	recSize int
	pos     int
	cycle   uint64
	hasNext bool
	cur     emittedRecord
}

func (s *sortedCGStream) valid() bool            { return s.hasNext }
func (s *sortedCGStream) peekTimestamp() int64   { return s.cur.ts }
func (s *sortedCGStream) current() emittedRecord { return s.cur }

func (s *sortedCGStream) advance() error {
	s.hasNext = false
	for s.pos < len(s.data) {
		if s.cg.cycles > 0 && s.cycle >= s.cg.cycles {
			return nil
		}
		if len(s.data)-s.pos < s.recSize {
			s.reader.addDiagnostic(int64(s.cg.address), "truncated record in group %q at data offset %d", s.cg.name, s.pos)
			return nil
		}
		record := s.data[s.pos : s.pos+s.recSize]
		s.pos += s.recSize
		cycle := s.cycle
		s.cycle++
		rec, ok := s.reader.decodeRecord(s.cg, s.plan, record, cycle)
		if !ok {
			continue
		}
		s.cur = rec
		s.hasNext = true
		return nil
	}
	return nil
}

type indexedCGStream struct {
	reader  *mf4Reader
	cg      *mdfChannelGroup
	plan    *rawPlan
	data    []byte
	offsets []int
	recSize int
	idx     int
	hasNext bool
	cur     emittedRecord
}

func (s *indexedCGStream) valid() bool            { return s.hasNext }
func (s *indexedCGStream) peekTimestamp() int64   { return s.cur.ts }
func (s *indexedCGStream) current() emittedRecord { return s.cur }

func (s *indexedCGStream) advance() error {
	s.hasNext = false
	for s.idx < len(s.offsets) {
		off := s.offsets[s.idx]
		cycle := uint64(s.idx)
		s.idx++
		record := s.data[off : off+s.recSize]
		rec, ok := s.reader.decodeRecord(s.cg, s.plan, record, cycle)
		if !ok {
			continue
		}
		s.cur = rec
		s.hasNext = true
		return nil
	}
	return nil
}

func (r *mf4Reader) decodeRecord(cg *mdfChannelGroup, plan *rawPlan, record []byte, cycleIdx uint64) (emittedRecord, bool) {
	if uint64(cg.sampleSize) > uint64(len(record)) {
		return emittedRecord{}, false
	}
	sample := record[:int(cg.sampleSize)]

	if plan.time.channelType != 3 && !channelIsValid(record, cg, plan.time) {
		return emittedRecord{}, false
	}

	var timeSec float64
	var ok bool
	if plan.time.channelType == 3 {
		timeSec, ok = plan.time.conversion.apply(float64(cycleIdx))
	} else {
		timeSec, ok = decodePhysical(sample, plan.time)
	}
	if !ok || math.IsNaN(timeSec) || math.IsInf(timeSec, 0) || timeSec < 0 {
		r.addDiagnostic(int64(cg.address), "invalid record timestamp")
		return emittedRecord{}, false
	}
	offsetNs, ok := secondsToNs(timeSec)
	if !ok {
		r.addDiagnostic(int64(cg.address), "record timestamp out of range")
		return emittedRecord{}, false
	}
	tsNs := r.startTime.UnixNano()
	if offsetNs > math.MaxInt64-tsNs {
		r.addDiagnostic(int64(cg.address), "record timestamp exceeds nanosecond Unix range")
		return emittedRecord{}, false
	}
	ts := time.Unix(0, tsNs+offsetNs).UTC()

	bus := plan.defaultBus
	if plan.bus != nil && channelIsValid(record, cg, plan.bus) {
		if rawBus, ok := decodeRaw(sample, plan.bus); ok && rawBus > 0 && rawBus <= 0xFFFF {
			bus = gocan.BusID(rawBus)
		}
	}
	if bus == 0 {
		if !r.mappedZeroBus {
			r.mappedZeroBus = true
			r.addDiagnostic(int64(cg.address), "missing or zero bus channel mapped to bus 1")
		}
		bus = 1
	}

	if plan.kind == rawFrameError {
		ev, err := gocan.NewErrorFrameEvent(bus, ts)
		if err != nil {
			r.addDiagnostic(int64(cg.address), "invalid CAN_ErrorFrame: %v", err)
			return emittedRecord{}, false
		}
		return emittedRecord{ts: ts.UnixNano(), isEvent: true, event: ev}, true
	}

	dir := gocan.DirectionReceive
	if plan.direction != nil && channelIsValid(record, cg, plan.direction) {
		if d, ok := decodeDirection(sample, plan.direction); ok {
			dir = d
		}
	}

	if !channelIsValid(record, cg, plan.id) {
		r.addDiagnostic(int64(cg.address), "CAN frame ID channel marked invalid")
		return emittedRecord{}, false
	}
	rawID, ok := decodeRaw(sample, plan.id)
	if !ok {
		r.addDiagnostic(int64(cg.address), "could not decode CAN ID")
		return emittedRecord{}, false
	}
	idVal := uint32(rawID & 0x1FFFFFFF)
	extended := idVal > gocan.MaxStandardID
	if plan.ide != nil && channelIsValid(record, cg, plan.ide) {
		if rawIDE, ok := decodeRaw(sample, plan.ide); ok {
			extended = rawIDE != 0
		}
	}

	var dlc uint8
	haveDLC := false
	if plan.dlc != nil && channelIsValid(record, cg, plan.dlc) {
		if rawDLC, ok := decodeRaw(sample, plan.dlc); ok && rawDLC <= 15 {
			dlc = uint8(rawDLC)
			haveDLC = true
		}
	}

	if plan.kind == rawFrameRemote {
		frame, err := gocan.NewRemoteFrame(idVal, dlc, extended)
		if err != nil {
			r.addDiagnostic(int64(cg.address), "invalid CAN_RemoteFrame: %v", err)
			return emittedRecord{}, false
		}
		return emittedRecord{
			ts: ts.UnixNano(),
			frame: gocan.FrameEvent{
				Bus:       bus,
				Timestamp: ts,
				Direction: dir,
				Frame:     frame,
			},
		}, true
	}

	// CAN_DataFrame
	var explicitLen int
	haveLen := false
	if plan.dataLength != nil && channelIsValid(record, cg, plan.dataLength) {
		if rawLen, ok := decodeRaw(sample, plan.dataLength); ok {
			if rawLen > gocan.MaxDataLength {
				r.addDiagnostic(int64(cg.address), "CAN_DataFrame DataLength %d exceeds 64", rawLen)
				return emittedRecord{}, false
			}
			explicitLen = int(rawLen)
			haveLen = true
		}
	}

	isFD := dlc > 8 || (haveLen && explicitLen > 8)
	if plan.edl != nil && channelIsValid(record, cg, plan.edl) {
		if rawEDL, ok := decodeRaw(sample, plan.edl); ok {
			isFD = rawEDL != 0
		}
	}

	if !haveDLC {
		if !haveLen {
			r.addDiagnostic(int64(cg.address), "CAN_DataFrame missing DLC and DataLength")
			return emittedRecord{}, false
		}
		d, err := gocan.LengthToDLC(explicitLen, isFD)
		if err != nil {
			r.addDiagnostic(int64(cg.address), "CAN_DataFrame invalid data length %d: %v", explicitLen, err)
			return emittedRecord{}, false
		}
		dlc = d
	}

	frameLen, err := gocan.DLCToLength(dlc, isFD)
	if err != nil {
		r.addDiagnostic(int64(cg.address), "CAN_DataFrame invalid DLC %d", dlc)
		return emittedRecord{}, false
	}

	// Do not fabricate zero bytes when DataLength reports fewer bytes than DLC requires.
	if haveLen && explicitLen != frameLen {
		r.addDiagnostic(int64(cg.address), "CAN_DataFrame DataLength %d does not match DLC %d (expected %d bytes)", explicitLen, dlc, frameLen)
		return emittedRecord{}, false
	}

	var flags gocan.FrameFlags
	if extended {
		flags |= gocan.FrameExtended
	}
	if isFD {
		flags |= gocan.FrameFD
		if plan.brs != nil && channelIsValid(record, cg, plan.brs) {
			if rawBRS, ok := decodeRaw(sample, plan.brs); ok && rawBRS != 0 {
				flags |= gocan.FrameBitRateSwitch
			}
		}
		if plan.esi != nil && channelIsValid(record, cg, plan.esi) {
			if rawESI, ok := decodeRaw(sample, plan.esi); ok && rawESI != 0 {
				flags |= gocan.FrameErrorStateIndicator
			}
		}
	}

	frame := gocan.Frame{
		ID:    idVal,
		DLC:   dlc,
		Flags: flags,
	}

	if frameLen > 0 {
		if plan.dataBytes == nil {
			r.addDiagnostic(int64(cg.address), "CAN_DataFrame missing DataBytes channel")
			return emittedRecord{}, false
		}
		if !channelIsValid(record, cg, plan.dataBytes) {
			r.addDiagnostic(int64(cg.address), "CAN_DataFrame DataBytes channel marked invalid")
			return emittedRecord{}, false
		}
		payload, ok := decodePayloadBytes(sample, plan.dataBytes, plan.vlsdData, frameLen)
		if !ok {
			r.addDiagnostic(int64(cg.address), "CAN_DataFrame payload truncated or unreadable")
			return emittedRecord{}, false
		}
		copy(frame.Data[:], payload)
	}

	ev := gocan.FrameEvent{
		Bus:       bus,
		Timestamp: ts,
		Direction: dir,
		Frame:     frame,
	}
	if err := ev.Validate(); err != nil {
		r.addDiagnostic(int64(cg.address), "invalid CAN_DataFrame: %v", err)
		return emittedRecord{}, false
	}
	return emittedRecord{ts: ts.UnixNano(), frame: ev}, true
}

func decodeDirection(record []byte, ch *mdfChannel) (gocan.Direction, bool) {
	// Support text-valued direction channels (dataType 6 = Latin-1, 7 = UTF-8).
	if ch.dataType == 6 || ch.dataType == 7 {
		if ch.bitOffset != 0 || ch.bitCount < 8 {
			return 0, false
		}
		byteLen := uint64(ch.bitCount / 8)
		start := uint64(ch.byteOffset)
		if start > uint64(len(record)) || byteLen > uint64(len(record))-start {
			return 0, false
		}
		raw := record[int(start):int(start+byteLen)]
		if idx := bytes.IndexByte(raw, 0); idx >= 0 {
			raw = raw[:idx]
		}
		text := strings.TrimSpace(string(raw))
		switch strings.ToLower(text) {
		case "tx", "txrq":
			return gocan.DirectionTransmit, true
		case "rx":
			return gocan.DirectionReceive, true
		default:
			return 0, false
		}
	}
	rawDir, ok := decodeRaw(record, ch)
	if !ok {
		return 0, false
	}
	if rawDir == 1 {
		return gocan.DirectionTransmit, true
	}
	return gocan.DirectionReceive, true
}

func (r *mf4Reader) parseMarkerEvents(rawEvents []mdfEvent) []gocan.Event {
	var out []gocan.Event
	for _, ev := range rawEvents {
		if ev.evType != eventMarker || ev.syncType != syncTime {
			continue
		}
		var offsetNs int64
		if ev.syncFactor == 1e-9 {
			if ev.syncBaseValue < 0 {
				continue
			}
			offsetNs = ev.syncBaseValue
		} else {
			sec := float64(ev.syncBaseValue) * ev.syncFactor
			ns, ok := secondsToNs(sec)
			if !ok {
				continue
			}
			offsetNs = ns
		}
		baseNs := r.startTime.UnixNano()
		if offsetNs > math.MaxInt64-baseNs {
			continue
		}
		ts := time.Unix(0, baseNs+offsetNs).UTC()

		parsed, label, ok := parseGocanMarker(ev.name, ev.comment, ts)
		if !ok {
			continue
		}
		if label != "" {
			if _, exists := r.busNames[parsed.Bus]; !exists {
				r.busNames[parsed.Bus] = label
			}
		}
		out = append(out, parsed)
	}
	return out
}

// parseGocanMarker parses event markers written by mf4.Writer.WriteEvent:
//   - "CAN<bus> [(<label>)] controller state" + comment "Bus=<n>; ControllerState=<...>; ErrorCountsKnown=<bool>[; TXErrorCount=<n>; RXErrorCount=<n>]"
//   - "CAN<bus> [(<label>)] error observation"
//   - "CAN<bus> [(<label>)] receive overrun"
func parseGocanMarker(name, comment string, ts time.Time) (gocan.Event, string, bool) {
	rest, ok := strings.CutPrefix(name, "CAN")
	if !ok {
		return gocan.Event{}, "", false
	}
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 {
		return gocan.Event{}, "", false
	}
	busNum, err := strconv.ParseUint(rest[:i], 10, 16)
	if err != nil || busNum == 0 {
		return gocan.Event{}, "", false
	}
	bus := gocan.BusID(busNum)
	tail := strings.TrimSpace(rest[i:])

	var label string
	var kindText string
	switch {
	case strings.HasSuffix(tail, "controller state"):
		kindText = "controller state"
		label = strings.TrimSpace(strings.TrimSuffix(tail, "controller state"))
	case strings.HasSuffix(tail, "error observation"):
		kindText = "error observation"
		label = strings.TrimSpace(strings.TrimSuffix(tail, "error observation"))
	case strings.HasSuffix(tail, "receive overrun"):
		kindText = "receive overrun"
		label = strings.TrimSpace(strings.TrimSuffix(tail, "receive overrun"))
	default:
		return gocan.Event{}, "", false
	}
	if strings.HasPrefix(label, "(") && strings.HasSuffix(label, ")") {
		label = label[1 : len(label)-1]
	} else {
		label = ""
	}

	switch kindText {
	case "error observation":
		ev, err := gocan.NewErrorFrameEvent(bus, ts)
		return ev, label, err == nil
	case "receive overrun":
		ev, err := gocan.NewReceiveOverrunEvent(bus, ts)
		return ev, label, err == nil
	case "controller state":
		tx := parseEVCommentTX(comment)
		fields := make(map[string]string)
		for _, part := range strings.Split(tx, ";") {
			k, v, found := strings.Cut(part, "=")
			if found {
				fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		var state gocan.ControllerState
		switch fields["ControllerState"] {
		case "active":
			state = gocan.ControllerActive
		case "warning":
			state = gocan.ControllerWarning
		case "passive":
			state = gocan.ControllerPassive
		case "bus_off":
			state = gocan.ControllerBusOff
		default:
			return gocan.Event{}, "", false
		}
		countsKnown := fields["ErrorCountsKnown"] == "true"
		var txErr, rxErr uint8
		if countsKnown {
			vTx, err1 := strconv.ParseUint(fields["TXErrorCount"], 10, 8)
			vRx, err2 := strconv.ParseUint(fields["RXErrorCount"], 10, 8)
			if err1 != nil || err2 != nil {
				return gocan.Event{}, "", false
			}
			txErr = uint8(vTx)
			rxErr = uint8(vRx)
		}
		ev, err := gocan.NewControllerStateEvent(bus, ts, state, txErr, rxErr, countsKnown)
		return ev, label, err == nil
	default:
		return gocan.Event{}, "", false
	}
}

func channelIsValid(record []byte, cg *mdfChannelGroup, ch *mdfChannel) bool {
	if ch.flags&0x01 != 0 {
		return false
	}
	if ch.flags&0x02 == 0 {
		return true
	}
	byteIdx := uint64(cg.sampleSize) + uint64(ch.invalidationBit>>3)
	bitIdx := ch.invalidationBit & 0x07
	if byteIdx >= uint64(len(record)) {
		return false
	}
	return record[int(byteIdx)]&(1<<bitIdx) == 0
}

func decodePhysical(record []byte, ch *mdfChannel) (float64, bool) {
	var raw float64
	switch ch.dataType {
	case 0, 1:
		v, ok := decodeRaw(record, ch)
		if !ok {
			return 0, false
		}
		raw = float64(v)
	case 2, 3:
		v, ok := decodeSigned(record, ch)
		if !ok {
			return 0, false
		}
		raw = float64(v)
	case 4, 5:
		v, ok := decodeFloat(record, ch)
		if !ok {
			return 0, false
		}
		raw = v
	default:
		return 0, false
	}
	return ch.conversion.apply(raw)
}

func decodeRaw(record []byte, ch *mdfChannel) (uint64, bool) {
	totalBits := uint64(ch.bitOffset) + uint64(ch.bitCount)
	if ch.bitCount == 0 || totalBits > 64 {
		return 0, false
	}
	size := (totalBits + 7) / 8
	start := uint64(ch.byteOffset)
	if start > uint64(len(record)) || size > uint64(len(record))-start {
		return 0, false
	}
	slice := record[int(start):int(start+size)]
	var raw uint64
	if ch.dataType == 0 || ch.dataType == 2 || ch.dataType == 4 {
		for i := len(slice) - 1; i >= 0; i-- {
			raw = (raw << 8) | uint64(slice[i])
		}
	} else {
		for i := range slice {
			raw = (raw << 8) | uint64(slice[i])
		}
	}
	raw >>= ch.bitOffset
	if ch.bitCount < 64 {
		raw &= (uint64(1) << ch.bitCount) - 1
	}
	return raw, true
}

func decodeSigned(record []byte, ch *mdfChannel) (int64, bool) {
	u, ok := decodeRaw(record, ch)
	if !ok {
		return 0, false
	}
	if ch.bitCount == 64 {
		return int64(u), true
	}
	sign := uint64(1) << (ch.bitCount - 1)
	if u&sign == 0 {
		return int64(u), true
	}
	mask := (uint64(1) << ch.bitCount) - 1
	return int64(u | ^mask), true
}

func decodeFloat(record []byte, ch *mdfChannel) (float64, bool) {
	raw, ok := decodeRaw(record, ch)
	if !ok {
		return 0, false
	}
	switch ch.bitCount {
	case 32:
		return float64(math.Float32frombits(uint32(raw))), true
	case 64:
		return math.Float64frombits(raw), true
	default:
		return 0, false
	}
}

func decodeUnsignedLE(record []byte, ch *mdfChannel) (uint64, bool) {
	totalBits := uint64(ch.bitOffset) + uint64(ch.bitCount)
	if ch.bitCount == 0 || totalBits > 64 {
		return 0, false
	}
	size := (totalBits + 7) / 8
	start := uint64(ch.byteOffset)
	if start > uint64(len(record)) || size > uint64(len(record))-start {
		return 0, false
	}
	slice := record[int(start):int(start+size)]
	var raw uint64
	for i := len(slice) - 1; i >= 0; i-- {
		raw = (raw << 8) | uint64(slice[i])
	}
	raw >>= ch.bitOffset
	if ch.bitCount < 64 {
		raw &= (uint64(1) << ch.bitCount) - 1
	}
	return raw, true
}

func decodePayloadBytes(record []byte, ch *mdfChannel, vlsdData []byte, length int) ([]byte, bool) {
	if length < 0 {
		return nil, false
	}
	wantLen := uint64(length)
	if ch.channelType == 1 {
		// MDF 4 §5.24: VLSD record offset is always an unsigned little-endian
		// integer regardless of the VLSD channel's payload data_type.
		offset, ok := decodeUnsignedLE(record, ch)
		vlsdLen := uint64(len(vlsdData))
		if !ok || offset > vlsdLen || vlsdLen-offset < 4 {
			return nil, false
		}
		off := int(offset)
		storedLen := uint64(binary.LittleEndian.Uint32(vlsdData[off : off+4]))
		if storedLen > vlsdLen-offset-4 || storedLen < wantLen {
			return nil, false
		}
		return vlsdData[off+4 : off+4+length], true
	}
	if ch.channelType != 0 || ch.dataType != dataTypeByteArray || ch.bitOffset != 0 {
		return nil, false
	}
	if wantLen > uint64(ch.bitCount/8) {
		return nil, false
	}
	start := uint64(ch.byteOffset)
	if start > uint64(len(record)) || wantLen > uint64(len(record))-start {
		return nil, false
	}
	return record[int(start):int(start+wantLen)], true
}

func secondsToNs(seconds float64) (int64, bool) {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return 0, false
	}
	ns := math.Round(seconds * 1e9)
	if ns < 0 || ns >= float64(math.MaxInt64) {
		return 0, false
	}
	return int64(ns), true
}
