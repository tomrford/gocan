package odx

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/tomrford/gocan/internal/xmldoc"
)

const (
	maxStructNesting = 64
	// maxLayoutBytes bounds static PDU/record layout sizes so malformed or
	// hostile ODX documents cannot trigger uint32 wraparound or excessive
	// allocation while compiling codecs.
	maxLayoutBytes uint64 = 1 << 20
)

func checkedLayoutByte(source, name string, val uint64) (uint32, error) {
	if val > maxLayoutBytes {
		return 0, sourceError(source, unsupportedf("%s layout offset/size %d exceeds supported limit of %d bytes", name, val, maxLayoutBytes))
	}
	return uint32(val), nil
}

func checkedAddLayout(source, name string, a, b uint64) (uint32, error) {
	if a > maxLayoutBytes || b > maxLayoutBytes || a+b > maxLayoutBytes {
		return 0, sourceError(source, unsupportedf("%s layout offset/size exceeds supported limit of %d bytes", name, maxLayoutBytes))
	}
	return uint32(a + b), nil
}

func checkedByteSpan(source, name string, bitPos uint8, bitLength uint32) (uint32, error) {
	span := (uint64(bitPos) + uint64(bitLength) + 7) / 8
	return checkedLayoutByte(source, name, span)
}

type stateIndex struct {
	statesByNode     map[*xmldoc.Element]State
	transitionsByKey map[*xmldoc.Element]StateTransition
}

func resolveDatabase(doc *Document, target *rawLayer) *Database {
	db := &Database{
		Layer:            target.info,
		Diagnostics:      append([]Diagnostic(nil), doc.Diagnostics...),
		servicesByName:   make(map[string]int),
		didsByName:       make(map[string]int),
		didsByIdentifier: make(map[uint16]int),
	}

	eff := buildEffectiveLayer(doc, target, db)
	db.Parents = eff.parents

	populateComParams(eff, db)
	stIdx := resolveStateCharts(doc, eff, db)

	r := &serviceResolver{
		doc:    doc,
		eff:    eff,
		db:     db,
		states: stIdx,
	}

	for _, dc := range eff.diagComms {
		switch dc.node.Name {
		case "SINGLE-ECU-JOB":
			meta := extractMetadata(dc.node)
			db.report(target.info.ShortName+"/DIAG-COMMS/"+meta.ShortName, meta, DiagnosticService,
				sourceError(dc.layer.source, unsupportedf("SINGLE-ECU-JOB %q is not supported", meta.ShortName)))
		case "DIAG-SERVICE":
			svc := r.resolveService(dc)
			idx := len(db.Services)
			db.Services = append(db.Services, svc)
			if svc.ShortName != "" {
				if _, exists := db.servicesByName[svc.ShortName]; exists {
					db.servicesByName[svc.ShortName] = -1
				} else {
					db.servicesByName[svc.ShortName] = idx
				}
			}
		}
	}

	collectDIDs(db)
	return db
}

func (db *Database) report(path string, source Metadata, kind DiagnosticKind, err error) {
	if err != nil {
		db.Diagnostics = append(db.Diagnostics, Diagnostic{
			Path:    path,
			Source:  source,
			Kind:    kind,
			Message: err.Error(),
		})
	}
}

func resolveStateCharts(doc *Document, eff *effectiveLayer, db *Database) stateIndex {
	idx := stateIndex{
		statesByNode:     make(map[*xmldoc.Element]State),
		transitionsByKey: make(map[*xmldoc.Element]StateTransition),
	}
	indexChart := func(scNode *xmldoc.Element, source string, addToDB bool) {
		chartMeta := extractMetadata(scNode)
		semantic := strings.ToUpper(strings.TrimSpace(scNode.ChildText("SEMANTIC")))
		bySN := make(map[string]State)
		for _, stateNode := range scNode.Child("STATES").ChildrenNamed("STATE") {
			st := State{
				Metadata:      extractMetadata(stateNode),
				Chart:         chartMeta,
				ChartSemantic: semantic,
			}
			idx.statesByNode[stateNode] = st
			if st.ShortName != "" {
				bySN[st.ShortName] = st
			}
			if addToDB {
				db.States = append(db.States, st)
				switch semantic {
				case "SESSION":
					db.Sessions = append(db.Sessions, st)
				case "SECURITY", "SECURITY-ACCESS":
					db.SecurityLevels = append(db.SecurityLevels, st)
				}
			}
		}
		for _, trNode := range scNode.Child("STATE-TRANSITIONS").ChildrenNamed("STATE-TRANSITION") {
			trMeta := extractMetadata(trNode)
			srcSN := trNode.Child("SOURCE-SNREF").Attr("SHORT-NAME")
			dstSN := trNode.Child("TARGET-SNREF").Attr("SHORT-NAME")
			from, okFrom := bySN[srcSN]
			to, okTo := bySN[dstSN]
			if !okFrom || !okTo {
				if addToDB {
					db.report(eff.target.info.ShortName+"/STATE-CHARTS/"+chartMeta.ShortName+"/"+trMeta.ShortName, trMeta, DiagnosticState,
						sourceError(source, invalidf("STATE-TRANSITION %q references unknown state (%q -> %q)", trMeta.ShortName, srcSN, dstSN)))
				}
				continue
			}
			idx.transitionsByKey[trNode] = StateTransition{
				Metadata: trMeta,
				From:     from,
				To:       to,
			}
		}
	}
	// Index all document state charts for ODXLINK reference resolution, then
	// populate db.States from the selected layer's effective state charts.
	effectiveCharts := make(map[*xmldoc.Element]bool, len(eff.stateCharts))
	for _, sc := range eff.stateCharts {
		effectiveCharts[sc.node] = true
		indexChart(sc.node, sc.layer.source, true)
	}
	for _, layer := range doc.index.layers {
		for _, scNode := range layer.node.Child("STATE-CHARTS").ChildrenNamed("STATE-CHART") {
			if !effectiveCharts[scNode] {
				indexChart(scNode, layer.source, false)
			}
		}
	}
	return idx
}

type serviceResolver struct {
	doc    *Document
	eff    *effectiveLayer
	db     *Database
	states stateIndex
}

func (r *serviceResolver) resolveRef(refNode *xmldoc.Element, owner *rawLayer) (*indexedNode, error) {
	return r.doc.index.resolveRef(refNode, owner.fragments, r.eff.importedByLayer[owner])
}

func (r *serviceResolver) resolveService(dc scopedNode) *Service {
	node := dc.node
	meta := extractMetadata(node)
	svcPath := r.eff.target.info.ShortName + "/DIAG-SERVICE/" + meta.ShortName
	svc := &Service{
		Metadata:         meta,
		Semantic:         node.Attr("SEMANTIC"),
		Addressing:       node.Attr("ADDRESSING"),
		TransmissionMode: node.Attr("TRANSMISSION-MODE"),
	}

	// Functional classes
	for _, fcRef := range node.Child("FUNCT-CLASS-REFS").ChildrenNamed("FUNCT-CLASS-REF") {
		entry, err := r.resolveRef(fcRef, dc.layer)
		if err != nil {
			r.db.report(svcPath+"/FUNCT-CLASS-REFS", meta, DiagnosticReference, sourceError(dc.layer.source, err))
			continue
		}
		svc.FunctionalClasses = append(svc.FunctionalClasses, extractMetadata(entry.node))
	}

	// Precondition states
	for _, stRef := range node.Child("PRE-CONDITION-STATE-REFS").ChildrenNamed("PRE-CONDITION-STATE-REF") {
		entry, err := r.resolveRef(stRef, dc.layer)
		if err != nil {
			r.db.report(svcPath+"/PRE-CONDITION-STATE-REFS", meta, DiagnosticState, sourceError(dc.layer.source, err))
			continue
		}
		if st, ok := r.states.statesByNode[entry.node]; ok {
			svc.Preconditions = append(svc.Preconditions, st)
		} else {
			svc.Preconditions = append(svc.Preconditions, State{Metadata: extractMetadata(entry.node)})
		}
	}

	// State transitions
	for _, trRef := range node.Child("STATE-TRANSITION-REFS").ChildrenNamed("STATE-TRANSITION-REF") {
		entry, err := r.resolveRef(trRef, dc.layer)
		if err != nil {
			r.db.report(svcPath+"/STATE-TRANSITION-REFS", meta, DiagnosticState, sourceError(dc.layer.source, err))
			continue
		}
		if tr, ok := r.states.transitionsByKey[entry.node]; ok {
			svc.Transitions = append(svc.Transitions, tr)
		} else {
			r.db.report(svcPath+"/STATE-TRANSITION-REFS", meta, DiagnosticState,
				sourceError(dc.layer.source, invalidf("STATE-TRANSITION-REF %q does not match an effective state transition", trRef.Attr("ID-REF"))))
		}
	}

	var svcErrs []error

	// Request
	if reqRef := node.Child("REQUEST-REF"); reqRef != nil {
		entry, err := r.resolveRef(reqRef, dc.layer)
		if err != nil {
			err = sourceError(dc.layer.source, err)
			svcErrs = append(svcErrs, err)
			r.db.report(svcPath+"/REQUEST", meta, DiagnosticReference, err)
		} else {
			reqOwner := entry.layer
			if reqOwner == nil {
				reqOwner = dc.layer
			}
			svc.Request = r.resolveMessage(svcPath+"/REQUEST", scopedNode{node: entry.node, layer: reqOwner, shortName: entry.node.ChildText("SHORT-NAME")})
		}
	}

	// Positive responses
	for i, prRef := range node.Child("POS-RESPONSE-REFS").ChildrenNamed("POS-RESPONSE-REF") {
		msgPath := fmt.Sprintf("%s/POS-RESPONSE[%d]", svcPath, i+1)
		entry, err := r.resolveRef(prRef, dc.layer)
		if err != nil {
			err = sourceError(dc.layer.source, err)
			svcErrs = append(svcErrs, err)
			r.db.report(msgPath, meta, DiagnosticReference, err)
			continue
		}
		prOwner := entry.layer
		if prOwner == nil {
			prOwner = dc.layer
		}
		svc.PositiveResponses = append(svc.PositiveResponses, r.resolveMessage(msgPath, scopedNode{node: entry.node, layer: prOwner, shortName: entry.node.ChildText("SHORT-NAME")}))
	}

	// Negative responses
	for i, nrRef := range node.Child("NEG-RESPONSE-REFS").ChildrenNamed("NEG-RESPONSE-REF") {
		msgPath := fmt.Sprintf("%s/NEG-RESPONSE[%d]", svcPath, i+1)
		entry, err := r.resolveRef(nrRef, dc.layer)
		if err != nil {
			err = sourceError(dc.layer.source, err)
			r.db.report(msgPath, meta, DiagnosticReference, err)
			continue
		}
		nrOwner := entry.layer
		if nrOwner == nil {
			nrOwner = dc.layer
		}
		svc.NegativeResponses = append(svc.NegativeResponses, r.resolveMessage(msgPath, scopedNode{node: entry.node, layer: nrOwner, shortName: entry.node.ChildText("SHORT-NAME")}))
	}

	if svc.Request != nil {
		svc.ServiceID = extractServiceID(svc.Request)
	}
	svc.Err = errors.Join(svcErrs...)
	return svc
}

func extractServiceID(req *Message) *uint8 {
	if req == nil {
		return nil
	}
	// Prefer explicit SEMANTIC="SERVICE-ID" 8-bit CODED-CONST.
	for _, p := range req.Parameters {
		if p.Kind == ParamCodedConst && p.Err == nil && p.BitLength == 8 && p.NumericValue != nil &&
			strings.EqualFold(p.Semantic, "SERVICE-ID") {
			v := uint8(*p.NumericValue)
			return &v
		}
	}
	// Fallback: 8-bit CODED-CONST at byte 0, bit 0.
	for _, p := range req.Parameters {
		if p.Kind == ParamCodedConst && p.Err == nil && p.BitLength == 8 && p.NumericValue != nil &&
			p.BytePosition != nil && *p.BytePosition == 0 && p.BitPosition == 0 {
			v := uint8(*p.NumericValue)
			return &v
		}
	}
	return nil
}

type layoutItem struct {
	param     Parameter
	isValue   bool
	fields    []Field
	byteStart uint32
	byteEnd   uint32 // static minimum end
	variable  bool
}

func (r *serviceResolver) resolveMessage(msgPath string, msgNode scopedNode) *Message {
	meta := extractMetadata(msgNode.node)
	msg := &Message{Metadata: meta}

	var problems []error
	var items []layoutItem
	var cursor uint32

	paramsNode := msgNode.node.Child("PARAMS")
	if paramsNode != nil {
		for _, pNode := range paramsNode.ChildrenNamed("PARAM") {
			item, nextCursor, err := r.resolveParam(msgNode.layer, pNode, 0, cursor, nil, make(map[*xmldoc.Element]bool), 0)
			msg.Parameters = append(msg.Parameters, item.param)
			if err != nil {
				problems = append(problems, err)
			} else {
				items = append(items, item)
			}
			cursor = nextCursor
		}
	}

	// Determine PrefixLength and collect all VALUE fields.
	var allFields []Field
	hasValues := false
	minValueByte := uint32(math.MaxUint32)
	for _, item := range items {
		if item.isValue {
			for _, f := range item.fields {
				hasValues = true
				if f.ByteOffset < minValueByte {
					minValueByte = f.ByteOffset
				}
				allFields = append(allFields, f)
			}
		}
	}

	if hasValues {
		prefix := minValueByte
		// Ensure no non-value parameter straddles the PrefixLength boundary
		// (e.g., a multi-byte masked constant starting before minValueByte and
		// sharing a byte with a VALUE field).
		for {
			pulled := false
			for _, item := range items {
				if !item.isValue && item.byteStart < prefix && item.byteEnd > prefix {
					prefix = item.byteStart
					pulled = true
				}
			}
			if !pulled {
				break
			}
		}
		msg.PrefixLength = prefix
	} else {
		var maxEnd uint32
		for _, item := range items {
			if item.byteEnd > maxEnd {
				maxEnd = item.byteEnd
			}
		}
		msg.PrefixLength = maxEnd
	}

	// Build Record from value fields shifted by PrefixLength.
	if hasValues {
		recFields := make([]Field, len(allFields))
		var minLen, maxLen uint32
		unbounded := false
		for i, f := range allFields {
			f.ByteOffset -= msg.PrefixLength
			recFields[i] = f
			fMin, fMax, fUnb, bErr := fieldByteBounds(msgNode.layer.source, f)
			if bErr != nil {
				problems = append(problems, bErr)
				continue
			}
			if fMin > minLen {
				minLen = fMin
			}
			if fUnb {
				unbounded = true
			} else if fMax > maxLen {
				maxLen = fMax
			}
		}
		// Account for enclosing STRUCTURE BYTE-SIZE padding and any trailing
		// non-value items (e.g. RESERVED padding or interleaved constants)
		// located at or after PrefixLength.
		var recNonValues []layoutItem
		for _, item := range items {
			if item.byteEnd > msg.PrefixLength {
				relEnd := item.byteEnd - msg.PrefixLength
				if relEnd > minLen {
					minLen = relEnd
				}
				if !unbounded && relEnd > maxLen {
					maxLen = relEnd
				}
			}
			if !item.isValue && item.byteStart >= msg.PrefixLength {
				recNonValues = append(recNonValues, item)
			}
		}
		if maxLen < minLen {
			maxLen = minLen
		}
		rec := &Record{
			Metadata:  meta,
			Name:      meta.ShortName,
			Length:    minLen,
			MaxLength: maxLen,
			Unbounded: unbounded,
			Fields:    recFields,
		}
		rec.codec = compileRecordCodec(rec, recNonValues, msg.PrefixLength, msgNode.layer.source)
		msg.Record = rec
		if rec.CodecError() != nil {
			r.db.report(msgPath, meta, DiagnosticCodec, rec.CodecError())
		}
	}

	msg.Err = errors.Join(problems...)
	if msg.Err != nil {
		r.db.report(msgPath, meta, DiagnosticMessage, msg.Err)
	}
	msg.codec = compileMessageCodec(msg, items, msgNode.layer.source)
	if msg.Err == nil && msg.codec != nil && msg.codec.err != nil {
		r.db.report(msgPath, meta, DiagnosticCodec, msg.codec.err)
	}
	return msg
}

func fieldByteBounds(source string, f Field) (minEnd, maxEnd uint32, unbounded bool, err error) {
	if f.Variable != nil {
		switch f.Encoding {
		case EncodingStructArray:
			if uint64(f.Variable.Min) > maxLayoutBytes/uint64(f.ItemByteSize) {
				return 0, 0, false, sourceError(source, unsupportedf("%s layout size exceeds supported limit", f.Name))
			}
			minEnd, err = checkedAddLayout(source, f.Name, uint64(f.ByteOffset), uint64(f.Variable.Min)*uint64(f.ItemByteSize))
			if err != nil {
				return 0, 0, false, err
			}
			if f.Variable.Unbounded {
				return minEnd, 0, true, nil
			}
			if uint64(f.Variable.Max) > maxLayoutBytes/uint64(f.ItemByteSize) {
				return 0, 0, false, sourceError(source, unsupportedf("%s layout size exceeds supported limit", f.Name))
			}
			maxEnd, err = checkedAddLayout(source, f.Name, uint64(f.ByteOffset), uint64(f.Variable.Max)*uint64(f.ItemByteSize))
			return minEnd, maxEnd, false, err
		default:
			minEnd, err = checkedAddLayout(source, f.Name, uint64(f.ByteOffset), uint64(f.Variable.Min))
			if err != nil {
				return 0, 0, false, err
			}
			if f.Variable.Unbounded {
				return minEnd, 0, true, nil
			}
			maxEnd, err = checkedAddLayout(source, f.Name, uint64(f.ByteOffset), uint64(f.Variable.Max))
			return minEnd, maxEnd, false, err
		}
	}
	if f.Encoding == EncodingStructArray {
		if uint64(f.ItemCount) > maxLayoutBytes/uint64(f.ItemByteSize) {
			return 0, 0, false, sourceError(source, unsupportedf("%s layout size exceeds supported limit", f.Name))
		}
		end, err := checkedAddLayout(source, f.Name, uint64(f.ByteOffset), uint64(f.ItemCount)*uint64(f.ItemByteSize))
		return end, end, false, err
	}
	span, err := checkedByteSpan(source, f.Name, f.BitPosition, f.BitLength)
	if err != nil {
		return 0, 0, false, err
	}
	end, err := checkedAddLayout(source, f.Name, uint64(f.ByteOffset), uint64(span))
	return end, end, false, err
}

func (r *serviceResolver) resolveParam(
	owner *rawLayer,
	pNode *xmldoc.Element,
	originByte uint32,
	cursor uint32,
	groups []Metadata,
	activeStructs map[*xmldoc.Element]bool,
	depth int,
) (layoutItem, uint32, error) {
	meta := extractMetadata(pNode)
	xsiType := pNode.XSIType()
	semantic := pNode.Attr("SEMANTIC")

	bytePos := cursor
	var explicitBytePos *uint32
	if bpStr := pNode.ChildText("BYTE-POSITION"); bpStr != "" {
		bp, err := strconv.ParseUint(bpStr, 10, 64)
		if err != nil {
			err = sourceError(owner.source, invalidf("PARAM %q has invalid BYTE-POSITION %q", meta.ShortName, bpStr))
			return layoutItem{param: Parameter{Metadata: meta, Kind: ParamOther, Semantic: semantic, Err: err}}, cursor, err
		}
		pos, err := checkedAddLayout(owner.source, meta.ShortName, uint64(originByte), bp)
		if err != nil {
			return layoutItem{param: Parameter{Metadata: meta, Kind: ParamOther, Semantic: semantic, Err: err}}, cursor, err
		}
		bytePos = pos
		explicitBytePos = &pos
	} else {
		pos := bytePos
		explicitBytePos = &pos
	}

	var bitPos uint8
	if bitStr := pNode.ChildText("BIT-POSITION"); bitStr != "" {
		bp, err := strconv.ParseUint(bitStr, 10, 8)
		if err != nil || bp > 7 {
			err = sourceError(owner.source, invalidf("PARAM %q has invalid BIT-POSITION %q", meta.ShortName, bitStr))
			return layoutItem{param: Parameter{Metadata: meta, Kind: ParamOther, Semantic: semantic, BytePosition: explicitBytePos, Err: err}}, cursor, err
		}
		bitPos = uint8(bp)
	}

	switch xsiType {
	case "CODED-CONST":
		p := Parameter{
			Metadata:     meta,
			Kind:         ParamCodedConst,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
			CodedValue:   pNode.ChildText("CODED-VALUE"),
		}
		dctNode := pNode.Child("DIAG-CODED-TYPE")
		if dctNode == nil {
			p.Err = sourceError(owner.source, invalidf("CODED-CONST %q is missing DIAG-CODED-TYPE", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		dct, err := parseDiagCodedType(owner.source, meta.ShortName, dctNode)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		if dct.variable != nil {
			p.Err = sourceError(owner.source, invalidf("CODED-CONST %q requires fixed length DIAG-CODED-TYPE", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		p.BitLength = dct.bitLength
		p.ByteOrder = dct.byteOrder
		p.Encoding = dct.encoding
		p.BitMask = dct.bitMask
		byteLen, err := checkedByteSpan(owner.source, meta.ShortName, bitPos, p.BitLength)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		next, err := checkedAddLayout(owner.source, meta.ShortName, uint64(bytePos), uint64(byteLen))
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		rawBytes, numVal, err := encodeCodedConst(owner.source, meta.ShortName, dct, p.CodedValue, bitPos)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		p.RawBytes = rawBytes
		p.NumericValue = numVal
		return layoutItem{param: p, byteStart: bytePos, byteEnd: next}, next, nil

	case "PHYS-CONST":
		p := Parameter{
			Metadata:     meta,
			Kind:         ParamPhysConst,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
			CodedValue:   pNode.ChildText("PHYS-CONSTANT-VALUE"),
		}
		dopScoped, err := r.resolveParamDOP(owner, pNode, meta.ShortName)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		if dopScoped.node.Name != "DATA-OBJECT-PROP" {
			p.Err = sourceError(owner.source, unsupportedf("PHYS-CONST %q referencing %s is unsupported", meta.ShortName, dopScoped.node.Name))
			return layoutItem{param: p}, cursor, p.Err
		}
		field, err := r.resolveDataObjectProp(dopScoped, meta, bytePos, bitPos, groups, nil)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		if field.Variable != nil {
			p.Err = sourceError(owner.source, invalidf("PHYS-CONST %q cannot use variable-length DOP", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		byteLen, err := checkedByteSpan(owner.source, meta.ShortName, bitPos, field.BitLength)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		next, err := checkedAddLayout(owner.source, meta.ShortName, uint64(bytePos), uint64(byteLen))
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		rawBytes, numVal, err := encodePhysConst(owner.source, field, p.CodedValue)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		p.BitLength = field.BitLength
		p.ByteOrder = field.ByteOrder
		p.Encoding = field.Encoding
		p.BitMask = field.BitMask
		p.RawBytes = rawBytes
		p.NumericValue = numVal
		return layoutItem{param: p, byteStart: bytePos, byteEnd: next}, next, nil

	case "MATCHING-REQUEST-PARAM":
		p := Parameter{
			Metadata:     meta,
			Kind:         ParamMatchingRequest,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
		}
		if bitPos != 0 {
			p.Err = sourceError(owner.source, invalidf("MATCHING-REQUEST-PARAM %q must be byte-aligned", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		reqPos64, err1 := strconv.ParseUint(pNode.ChildText("REQUEST-BYTE-POS"), 10, 64)
		byteLen64, err2 := strconv.ParseUint(pNode.ChildText("BYTE-LENGTH"), 10, 64)
		if err1 != nil || err2 != nil || byteLen64 == 0 {
			p.Err = sourceError(owner.source, invalidf("MATCHING-REQUEST-PARAM %q has invalid REQUEST-BYTE-POS or BYTE-LENGTH", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		reqPos, err := checkedLayoutByte(owner.source, meta.ShortName, reqPos64)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		if _, err := checkedAddLayout(owner.source, meta.ShortName, reqPos64, byteLen64); err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		next, err := checkedAddLayout(owner.source, meta.ShortName, uint64(bytePos), byteLen64)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		p.RequestBytePosition = &reqPos
		p.BitLength = uint32(byteLen64) * 8
		return layoutItem{param: p, byteStart: bytePos, byteEnd: next}, next, nil

	case "RESERVED":
		p := Parameter{
			Metadata:     meta,
			Kind:         ParamReserved,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
		}
		bl64, err := strconv.ParseUint(pNode.ChildText("BIT-LENGTH"), 10, 32)
		if err != nil || bl64 == 0 {
			p.Err = sourceError(owner.source, invalidf("RESERVED %q has invalid BIT-LENGTH", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		p.BitLength = uint32(bl64)
		byteLen, err := checkedByteSpan(owner.source, meta.ShortName, bitPos, p.BitLength)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		next, err := checkedLayoutByte(owner.source, meta.ShortName, uint64(bytePos)+uint64(byteLen))
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		return layoutItem{param: p, byteStart: bytePos, byteEnd: next}, next, nil

	case "NRC-CONST":
		p := Parameter{
			Metadata:     meta,
			Kind:         ParamNRCConst,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
		}
		dctNode := pNode.Child("DIAG-CODED-TYPE")
		if dctNode == nil {
			p.Err = sourceError(owner.source, invalidf("NRC-CONST %q is missing DIAG-CODED-TYPE", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		dct, err := parseDiagCodedType(owner.source, meta.ShortName, dctNode)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		if dct.variable != nil {
			p.Err = sourceError(owner.source, invalidf("NRC-CONST %q requires fixed length DIAG-CODED-TYPE", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		p.BitLength = dct.bitLength
		p.ByteOrder = dct.byteOrder
		p.Encoding = dct.encoding
		p.BitMask = dct.bitMask
		byteLen, err := checkedByteSpan(owner.source, meta.ShortName, bitPos, p.BitLength)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		next, err := checkedAddLayout(owner.source, meta.ShortName, uint64(bytePos), uint64(byteLen))
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		cvNodes := pNode.Child("CODED-VALUES").ChildrenNamed("CODED-VALUE")
		if len(cvNodes) == 0 {
			p.Err = sourceError(owner.source, invalidf("NRC-CONST %q has no CODED-VALUES", meta.ShortName))
			return layoutItem{param: p}, cursor, p.Err
		}
		p.CodedValue = cvNodes[0].Text()
		for _, cvNode := range cvNodes {
			rawBytes, _, err := encodeCodedConst(owner.source, meta.ShortName, dct, cvNode.Text(), bitPos)
			if err != nil {
				p.Err = err
				return layoutItem{param: p}, cursor, err
			}
			p.AllowedRawBytes = append(p.AllowedRawBytes, rawBytes)
		}
		if len(p.AllowedRawBytes) == 1 {
			p.RawBytes = p.AllowedRawBytes[0]
		}
		return layoutItem{param: p, byteStart: bytePos, byteEnd: next}, next, nil

	case "VALUE":
		p := Parameter{
			Metadata:     meta,
			Kind:         ParamValue,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
		}
		var physDefault *string
		if dv := pNode.Child("PHYSICAL-DEFAULT-VALUE"); dv != nil {
			s := dv.Text()
			physDefault = &s
		}
		dopScoped, err := r.resolveParamDOP(owner, pNode, meta.ShortName)
		if err != nil {
			p.Err = err
			return layoutItem{param: p}, cursor, err
		}
		switch dopScoped.node.Name {
		case "DATA-OBJECT-PROP":
			field, err := r.resolveDataObjectProp(dopScoped, meta, bytePos, bitPos, groups, physDefault)
			if err != nil {
				p.Err = err
				return layoutItem{param: p}, cursor, err
			}
			p.BitLength = field.BitLength
			minEnd, _, _, err := fieldByteBounds(owner.source, field)
			if err != nil {
				p.Err = err
				return layoutItem{param: p}, cursor, err
			}
			return layoutItem{
				param:     p,
				isValue:   true,
				fields:    []Field{field},
				byteStart: bytePos,
				byteEnd:   minEnd,
				variable:  field.Variable != nil,
			}, minEnd, nil

		case "STRUCTURE":
			if bitPos != 0 {
				p.Err = sourceError(owner.source, invalidf("STRUCTURE PARAM %q must be byte-aligned", meta.ShortName))
				return layoutItem{param: p}, cursor, p.Err
			}
			fields, structEnd, isVar, err := r.resolveStructure(dopScoped, bytePos, appendGroup(groups, meta, extractMetadata(dopScoped.node)), activeStructs, depth+1)
			if err != nil {
				p.Err = err
				return layoutItem{param: p}, cursor, err
			}
			p.BitLength = (structEnd - bytePos) * 8
			return layoutItem{
				param:     p,
				isValue:   true,
				fields:    fields,
				byteStart: bytePos,
				byteEnd:   structEnd,
				variable:  isVar,
			}, structEnd, nil

		case "STATIC-FIELD":
			if bitPos != 0 {
				p.Err = sourceError(owner.source, invalidf("STATIC-FIELD PARAM %q must be byte-aligned", meta.ShortName))
				return layoutItem{param: p}, cursor, p.Err
			}
			field, end, err := r.resolveStaticField(dopScoped, meta, bytePos, groups, activeStructs, depth+1)
			if err != nil {
				p.Err = err
				return layoutItem{param: p}, cursor, err
			}
			p.BitLength = (end - bytePos) * 8
			return layoutItem{
				param:     p,
				isValue:   true,
				fields:    []Field{field},
				byteStart: bytePos,
				byteEnd:   end,
			}, end, nil

		case "END-OF-PDU-FIELD":
			if bitPos != 0 {
				p.Err = sourceError(owner.source, invalidf("END-OF-PDU-FIELD PARAM %q must be byte-aligned", meta.ShortName))
				return layoutItem{param: p}, cursor, p.Err
			}
			field, end, err := r.resolveEndOfPduField(dopScoped, meta, bytePos, groups, activeStructs, depth+1)
			if err != nil {
				p.Err = err
				return layoutItem{param: p}, cursor, err
			}
			return layoutItem{
				param:     p,
				isValue:   true,
				fields:    []Field{field},
				byteStart: bytePos,
				byteEnd:   end,
				variable:  true,
			}, end, nil

		default:
			p.Err = sourceError(owner.source, unsupportedf("PARAM %q references unsupported DOP kind %s", meta.ShortName, dopScoped.node.Name))
			return layoutItem{param: p}, cursor, p.Err
		}

	default:
		err := sourceError(owner.source, unsupportedf("PARAM %q uses unsupported xsi:type %q", meta.ShortName, xsiType))
		return layoutItem{param: Parameter{
			Metadata:     meta,
			Kind:         ParamOther,
			Semantic:     semantic,
			BytePosition: explicitBytePos,
			BitPosition:  bitPos,
			Err:          err,
		}}, cursor, err
	}
}

func (r *serviceResolver) resolveParamDOP(owner *rawLayer, pNode *xmldoc.Element, paramName string) (scopedNode, error) {
	if dopRef := pNode.Child("DOP-REF"); dopRef != nil {
		entry, err := r.resolveRef(dopRef, owner)
		if err != nil {
			return scopedNode{}, sourceError(owner.source, fmt.Errorf("PARAM %q: %w", paramName, err))
		}
		targetLayer := entry.layer
		if targetLayer == nil {
			targetLayer = owner
		}
		return scopedNode{node: entry.node, layer: targetLayer, shortName: entry.node.ChildText("SHORT-NAME")}, nil
	}
	if snRef := pNode.Child("DOP-SNREF"); snRef != nil {
		sn := snRef.Attr("SHORT-NAME")
		return r.resolveDOPBySN(owner.source, paramName, sn)
	}
	return scopedNode{}, sourceError(owner.source, invalidf("PARAM %q has neither DOP-REF nor DOP-SNREF", paramName))
}

func (r *serviceResolver) resolveDOPBySN(source, contextName, sn string) (scopedNode, error) {
	if sn == "" {
		return scopedNode{}, sourceError(source, invalidf("%s has empty DOP-SNREF", contextName))
	}
	for _, m := range []map[string]scopedNode{
		r.eff.dopsBySN,
		r.eff.structuresBySN,
		r.eff.staticFieldsBySN,
		r.eff.eopFieldsBySN,
		r.eff.otherDOPsBySN,
	} {
		if s, ok := m[sn]; ok {
			return s, nil
		}
	}
	return scopedNode{}, sourceError(source, invalidf("%s references unknown DOP short-name %q", contextName, sn))
}

func (r *serviceResolver) resolveStructure(
	structScoped scopedNode,
	originByte uint32,
	groups []Metadata,
	activeStructs map[*xmldoc.Element]bool,
	depth int,
) ([]Field, uint32, bool, error) {
	if depth > maxStructNesting {
		return nil, originByte, false, sourceError(structScoped.layer.source, unsupportedf("STRUCTURE %q exceeds maximum nesting depth %d", structScoped.shortName, maxStructNesting))
	}
	if activeStructs[structScoped.node] {
		return nil, originByte, false, sourceError(structScoped.layer.source, invalidf("STRUCTURE %q forms a reference cycle", structScoped.shortName))
	}
	activeStructs[structScoped.node] = true
	defer delete(activeStructs, structScoped.node)

	var fields []Field
	var structItems []layoutItem
	cursor := originByte
	maxEnd := originByte
	isVar := false
	var varStart uint32
	var varName string

	for _, pNode := range structScoped.node.Child("PARAMS").ChildrenNamed("PARAM") {
		item, nextCursor, err := r.resolveParam(structScoped.layer, pNode, originByte, cursor, groups, activeStructs, depth)
		if err != nil {
			return nil, originByte, false, err
		}
		if item.isValue {
			fields = append(fields, item.fields...)
		} else if item.param.Kind != ParamReserved {
			return nil, originByte, false, sourceError(structScoped.layer.source, unsupportedf("STRUCTURE %q contains unsupported non-value PARAM %q (%s)", structScoped.shortName, item.param.ShortName, item.param.Kind))
		}
		if item.variable {
			if isVar {
				return nil, originByte, false, sourceError(structScoped.layer.source, unsupportedf("STRUCTURE %q has multiple variable-length fields", structScoped.shortName))
			}
			isVar = true
			varStart = item.byteStart
			varName = item.param.ShortName
		}
		structItems = append(structItems, item)
		if item.byteEnd > maxEnd {
			maxEnd = item.byteEnd
		}
		cursor = nextCursor
	}

	if isVar {
		for _, item := range structItems {
			if item.variable {
				continue
			}
			if item.byteStart >= varStart || item.byteEnd > varStart {
				return nil, originByte, false, sourceError(structScoped.layer.source, unsupportedf("STRUCTURE %q variable-length field %q cannot overlap or precede %q", structScoped.shortName, varName, item.param.ShortName))
			}
		}
	}

	if bsStr := structScoped.node.ChildText("BYTE-SIZE"); bsStr != "" {
		bs, err := strconv.ParseUint(bsStr, 10, 64)
		if err != nil {
			return nil, originByte, false, sourceError(structScoped.layer.source, invalidf("STRUCTURE %q has invalid BYTE-SIZE %q", structScoped.shortName, bsStr))
		}
		if isVar {
			return nil, originByte, false, sourceError(structScoped.layer.source, unsupportedf("STRUCTURE %q with variable-length field cannot declare fixed BYTE-SIZE", structScoped.shortName))
		}
		declaredEnd, err := checkedAddLayout(structScoped.layer.source, structScoped.shortName, uint64(originByte), bs)
		if err != nil {
			return nil, originByte, false, err
		}
		if declaredEnd < maxEnd {
			return nil, originByte, false, sourceError(structScoped.layer.source, invalidf("STRUCTURE %q fields exceed declared BYTE-SIZE %d", structScoped.shortName, bs))
		}
		maxEnd = declaredEnd
	}
	return fields, maxEnd, isVar, nil
}

func (r *serviceResolver) resolveBasicStructure(fieldScoped scopedNode, kind string) (scopedNode, error) {
	if ref := fieldScoped.node.Child("BASIC-STRUCTURE-REF"); ref != nil {
		entry, err := r.resolveRef(ref, fieldScoped.layer)
		if err != nil {
			return scopedNode{}, sourceError(fieldScoped.layer.source, fmt.Errorf("%s %q: %w", kind, fieldScoped.shortName, err))
		}
		if entry.node.Name != "STRUCTURE" {
			return scopedNode{}, sourceError(fieldScoped.layer.source, unsupportedf("%s %q references %s instead of STRUCTURE", kind, fieldScoped.shortName, entry.node.Name))
		}
		owner := entry.layer
		if owner == nil {
			owner = fieldScoped.layer
		}
		return scopedNode{node: entry.node, layer: owner, shortName: entry.node.ChildText("SHORT-NAME")}, nil
	}
	if snRef := fieldScoped.node.Child("BASIC-STRUCTURE-SNREF"); snRef != nil {
		sn := snRef.Attr("SHORT-NAME")
		if s, ok := r.eff.structuresBySN[sn]; ok {
			return s, nil
		}
		return scopedNode{}, sourceError(fieldScoped.layer.source, invalidf("%s %q references unknown STRUCTURE short-name %q", kind, fieldScoped.shortName, sn))
	}
	return scopedNode{}, sourceError(fieldScoped.layer.source, invalidf("%s %q has no BASIC-STRUCTURE-REF or BASIC-STRUCTURE-SNREF", kind, fieldScoped.shortName))
}

func (r *serviceResolver) resolveStaticField(
	fieldScoped scopedNode,
	paramMeta Metadata,
	bytePos uint32,
	groups []Metadata,
	activeStructs map[*xmldoc.Element]bool,
	depth int,
) (Field, uint32, error) {
	count64, err1 := strconv.ParseUint(fieldScoped.node.ChildText("FIXED-NUMBER-OF-ITEMS"), 10, 64)
	itemSize64, err2 := strconv.ParseUint(fieldScoped.node.ChildText("ITEM-BYTE-SIZE"), 10, 64)
	if err1 != nil || err2 != nil || itemSize64 == 0 {
		return Field{}, bytePos, sourceError(fieldScoped.layer.source, invalidf("STATIC-FIELD %q has invalid item count or byte size", fieldScoped.shortName))
	}
	itemSize, err := checkedLayoutByte(fieldScoped.layer.source, fieldScoped.shortName, itemSize64)
	if err != nil {
		return Field{}, bytePos, err
	}
	if count64 > maxLayoutBytes/itemSize64 {
		return Field{}, bytePos, sourceError(fieldScoped.layer.source, unsupportedf("STATIC-FIELD %q total size exceeds supported limit", fieldScoped.shortName))
	}
	end, err := checkedLayoutByte(fieldScoped.layer.source, fieldScoped.shortName, uint64(bytePos)+count64*itemSize64)
	if err != nil {
		return Field{}, bytePos, err
	}
	structScoped, err := r.resolveBasicStructure(fieldScoped, "STATIC-FIELD")
	if err != nil {
		return Field{}, bytePos, err
	}
	elements, itemEnd, isVar, err := r.resolveStructure(structScoped, 0, nil, activeStructs, depth+1)
	if err != nil {
		return Field{}, bytePos, err
	}
	if isVar {
		return Field{}, bytePos, sourceError(fieldScoped.layer.source, unsupportedf("STATIC-FIELD %q item structure must have fixed length", fieldScoped.shortName))
	}
	if itemEnd > itemSize {
		return Field{}, bytePos, sourceError(fieldScoped.layer.source, invalidf("STATIC-FIELD %q item structure (%d bytes) exceeds ITEM-BYTE-SIZE (%d)", fieldScoped.shortName, itemEnd, itemSize))
	}
	field := Field{
		Metadata:     paramMeta,
		Datatype:     extractMetadata(fieldScoped.node),
		Groups:       groups,
		Name:         paramMeta.ShortName,
		ByteOffset:   bytePos,
		ByteOrder:    binary.BigEndian,
		Encoding:     EncodingStructArray,
		ItemCount:    uint32(count64),
		ItemByteSize: itemSize,
		Elements:     elements,
	}
	return field, end, nil
}

func (r *serviceResolver) resolveEndOfPduField(
	fieldScoped scopedNode,
	paramMeta Metadata,
	bytePos uint32,
	groups []Metadata,
	activeStructs map[*xmldoc.Element]bool,
	depth int,
) (Field, uint32, error) {
	structScoped, err := r.resolveBasicStructure(fieldScoped, "END-OF-PDU-FIELD")
	if err != nil {
		return Field{}, bytePos, err
	}
	elements, itemEnd, isVar, err := r.resolveStructure(structScoped, 0, nil, activeStructs, depth+1)
	if err != nil {
		return Field{}, bytePos, err
	}
	if isVar || itemEnd == 0 {
		return Field{}, bytePos, sourceError(fieldScoped.layer.source, unsupportedf("END-OF-PDU-FIELD %q requires a non-empty fixed-size item structure", fieldScoped.shortName))
	}
	var minItems uint32
	if s := fieldScoped.node.ChildText("MIN-NUMBER-OF-ITEMS"); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return Field{}, bytePos, sourceError(fieldScoped.layer.source, invalidf("END-OF-PDU-FIELD %q has invalid MIN-NUMBER-OF-ITEMS %q", fieldScoped.shortName, s))
		}
		if v > maxLayoutBytes/uint64(itemEnd) {
			return Field{}, bytePos, sourceError(fieldScoped.layer.source, unsupportedf("END-OF-PDU-FIELD %q minimum size exceeds supported limit", fieldScoped.shortName))
		}
		minItems = uint32(v)
	}
	extent := &Extent{Min: minItems, Unbounded: true}
	if s := fieldScoped.node.ChildText("MAX-NUMBER-OF-ITEMS"); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return Field{}, bytePos, sourceError(fieldScoped.layer.source, invalidf("END-OF-PDU-FIELD %q has invalid MAX-NUMBER-OF-ITEMS %q", fieldScoped.shortName, s))
		}
		if v < uint64(minItems) {
			return Field{}, bytePos, sourceError(fieldScoped.layer.source, invalidf("END-OF-PDU-FIELD %q has MAX-NUMBER-OF-ITEMS < MIN-NUMBER-OF-ITEMS", fieldScoped.shortName))
		}
		if v > maxLayoutBytes/uint64(itemEnd) {
			return Field{}, bytePos, sourceError(fieldScoped.layer.source, unsupportedf("END-OF-PDU-FIELD %q maximum size exceeds supported limit", fieldScoped.shortName))
		}
		extent.Max = uint32(v)
		extent.Unbounded = false
	}
	end, err := checkedLayoutByte(fieldScoped.layer.source, fieldScoped.shortName, uint64(bytePos)+uint64(minItems)*uint64(itemEnd))
	if err != nil {
		return Field{}, bytePos, err
	}
	field := Field{
		Metadata:     paramMeta,
		Datatype:     extractMetadata(fieldScoped.node),
		Groups:       groups,
		Name:         paramMeta.ShortName,
		ByteOffset:   bytePos,
		ByteOrder:    binary.BigEndian,
		Encoding:     EncodingStructArray,
		ItemByteSize: itemEnd,
		Variable:     extent,
		Termination:  TerminationEndOfPDU,
		Elements:     elements,
	}
	return field, end, nil
}

type parsedDCT struct {
	encoding    Encoding
	byteOrder   binary.ByteOrder
	bitLength   uint32
	bitMask     *uint64
	variable    *Extent
	termination Termination
}

func parseDiagCodedType(source, name string, node *xmldoc.Element) (parsedDCT, error) {
	xsiType := node.XSIType()
	baseDataType := Encoding(node.Attr("BASE-DATA-TYPE"))
	switch baseDataType {
	case EncodingUnsigned, EncodingSigned, EncodingFloat, EncodingDouble,
		EncodingASCII, EncodingUTF8, EncodingUnicode2, EncodingByteField:
	default:
		return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported BASE-DATA-TYPE %q", name, baseDataType))
	}

	// Validate BASE-TYPE-ENCODING.
	if bte := strings.TrimSpace(node.Attr("BASE-TYPE-ENCODING")); bte != "" {
		switch baseDataType {
		case EncodingUnsigned, EncodingFloat, EncodingDouble, EncodingByteField:
			if bte != "NONE" {
				return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported BASE-TYPE-ENCODING %q for %s", name, bte, baseDataType))
			}
		case EncodingSigned:
			if bte != "2C" {
				return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported BASE-TYPE-ENCODING %q for A_INT32", name, bte))
			}
		case EncodingASCII:
			if bte != "ISO-8859-1" && bte != "ISO-8859-2" && bte != "WINDOWS-1252" && bte != "UTF-8" {
				return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported BASE-TYPE-ENCODING %q for A_ASCIISTRING", name, bte))
			}
		case EncodingUTF8:
			if bte != "UTF-8" {
				return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported BASE-TYPE-ENCODING %q for A_UTF8STRING", name, bte))
			}
		case EncodingUnicode2:
			if bte != "UCS-2" && bte != "UTF-16" {
				return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported BASE-TYPE-ENCODING %q for A_UNICODE2STRING", name, bte))
			}
		}
	}

	// IS-HIGHLOW-BYTE-ORDER defaults to true (big-endian) in ODX.
	byteOrder := binary.ByteOrder(binary.BigEndian)
	if rawBO, ok := node.Lookup("IS-HIGHLOW-BYTE-ORDER"); ok {
		b, err := parseODXBool(rawBO)
		if err != nil {
			return parsedDCT{}, sourceError(source, invalidf("%s has invalid IS-HIGHLOW-BYTE-ORDER %q", name, rawBO))
		}
		if !b {
			byteOrder = binary.LittleEndian
		}
	}

	switch xsiType {
	case "STANDARD-LENGTH-TYPE":
		bl64, err := strconv.ParseUint(node.ChildText("BIT-LENGTH"), 10, 32)
		if err != nil || bl64 == 0 {
			return parsedDCT{}, sourceError(source, invalidf("%s has invalid BIT-LENGTH %q", name, node.ChildText("BIT-LENGTH")))
		}
		var bitMask *uint64
		if maskStr := node.ChildText("BIT-MASK"); maskStr != "" {
			if rawCond, ok := node.Lookup("IS-CONDENSED"); ok {
				if cond, err := parseODXBool(rawCond); err == nil && cond {
					return parsedDCT{}, sourceError(source, unsupportedf("%s uses condensed BIT-MASK which is unsupported", name))
				}
			}
			maskVal, err := strconv.ParseUint(maskStr, 16, 64)
			if err != nil {
				return parsedDCT{}, sourceError(source, invalidf("%s has invalid BIT-MASK %q", name, maskStr))
			}
			bitMask = &maskVal
		}
		return parsedDCT{
			encoding:  baseDataType,
			byteOrder: byteOrder,
			bitLength: uint32(bl64),
			bitMask:   bitMask,
		}, nil

	case "MIN-MAX-LENGTH-TYPE":
		switch baseDataType {
		case EncodingByteField, EncodingASCII, EncodingUTF8, EncodingUnicode2:
		default:
			return parsedDCT{}, sourceError(source, invalidf("%s MIN-MAX-LENGTH-TYPE does not allow BASE-DATA-TYPE %s", name, baseDataType))
		}
		min64, err := strconv.ParseUint(node.ChildText("MIN-LENGTH"), 10, 32)
		if err != nil {
			return parsedDCT{}, sourceError(source, invalidf("%s has invalid MIN-LENGTH %q", name, node.ChildText("MIN-LENGTH")))
		}
		extent := &Extent{Min: uint32(min64), Unbounded: true}
		if maxStr := node.ChildText("MAX-LENGTH"); maxStr != "" {
			max64, err := strconv.ParseUint(maxStr, 10, 32)
			if err != nil {
				return parsedDCT{}, sourceError(source, invalidf("%s has invalid MAX-LENGTH %q", name, maxStr))
			}
			if max64 < min64 {
				return parsedDCT{}, sourceError(source, invalidf("%s has MAX-LENGTH (%d) < MIN-LENGTH (%d)", name, max64, min64))
			}
			extent.Max = uint32(max64)
			extent.Unbounded = false
		}
		term := Termination(node.Attr("TERMINATION"))
		switch term {
		case TerminationEndOfPDU, TerminationZero, TerminationHexFF:
		default:
			return parsedDCT{}, sourceError(source, invalidf("%s has unknown TERMINATION %q", name, term))
		}
		return parsedDCT{
			encoding:    baseDataType,
			byteOrder:   byteOrder,
			variable:    extent,
			termination: term,
		}, nil

	default:
		return parsedDCT{}, sourceError(source, unsupportedf("%s uses unsupported DIAG-CODED-TYPE %q", name, xsiType))
	}
}

func (r *serviceResolver) resolveDataObjectProp(
	dopScoped scopedNode,
	paramMeta Metadata,
	bytePos uint32,
	bitPos uint8,
	groups []Metadata,
	physDefault *string,
) (Field, error) {
	dopNode := dopScoped.node
	source := dopScoped.layer.source
	dopMeta := extractMetadata(dopNode)

	dctNode := dopNode.Child("DIAG-CODED-TYPE")
	if dctNode == nil {
		return Field{}, sourceError(source, invalidf("DOP %q is missing DIAG-CODED-TYPE", dopMeta.ShortName))
	}
	dct, err := parseDiagCodedType(source, paramMeta.ShortName, dctNode)
	if err != nil {
		return Field{}, err
	}

	field := Field{
		Metadata:        paramMeta,
		Datatype:        dopMeta,
		Groups:          groups,
		Name:            paramMeta.ShortName,
		ByteOffset:      bytePos,
		BitPosition:     bitPos,
		BitLength:       dct.bitLength,
		ByteOrder:       dct.byteOrder,
		Encoding:        dct.encoding,
		BitMask:         dct.bitMask,
		Variable:        dct.variable,
		Termination:     dct.termination,
		PhysicalDefault: physDefault,
	}

	// Unit resolution (UNIT-REF or UNIT-SNREF).
	if unitRef := dopNode.Child("UNIT-REF"); unitRef != nil {
		if entry, err := r.resolveRef(unitRef, dopScoped.layer); err == nil {
			field.Unit = unitDisplayName(entry.node)
		}
	} else if unitSNRef := dopNode.Child("UNIT-SNREF"); unitSNRef != nil {
		if u, ok := r.eff.unitsBySN[unitSNRef.Attr("SHORT-NAME")]; ok {
			field.Unit = unitDisplayName(u.node)
		}
	}

	// COMPU-METHOD resolution.
	physType := Encoding(dopNode.Child("PHYSICAL-TYPE").Attr("BASE-DATA-TYPE"))
	if cmNode := dopNode.Child("COMPU-METHOD"); cmNode != nil {
		if err := parseCompuMethod(source, &field, cmNode, physType); err != nil {
			return Field{}, err
		}
	}

	return field, nil
}

func unitDisplayName(unitNode *xmldoc.Element) string {
	if dn := unitNode.ChildText("DISPLAY-NAME"); dn != "" {
		return dn
	}
	return unitNode.ChildText("SHORT-NAME")
}

func parseCompuMethod(source string, field *Field, cmNode *xmldoc.Element, physType Encoding) error {
	category := strings.TrimSpace(cmNode.ChildText("CATEGORY"))
	switch category {
	case "", "IDENTICAL":
		return nil

	case "LINEAR":
		citp := cmNode.Child("COMPU-INTERNAL-TO-PHYS")
		if citp == nil {
			return sourceError(source, invalidf("field %q: LINEAR COMPU-METHOD requires COMPU-INTERNAL-TO-PHYS", field.Name))
		}
		scales := citp.Child("COMPU-SCALES").ChildrenNamed("COMPU-SCALE")
		if len(scales) != 1 {
			return sourceError(source, invalidf("field %q: LINEAR COMPU-METHOD expects 1 COMPU-SCALE, got %d", field.Name, len(scales)))
		}
		conv, err := parseLinearScale(source, field.Name, scales[0], physType)
		if err != nil {
			return err
		}
		field.Conversion = conv
		return nil

	case "TEXTTABLE":
		citp := cmNode.Child("COMPU-INTERNAL-TO-PHYS")
		if citp == nil {
			return sourceError(source, invalidf("field %q: TEXTTABLE COMPU-METHOD requires COMPU-INTERNAL-TO-PHYS", field.Name))
		}
		for _, scale := range citp.Child("COMPU-SCALES").ChildrenNamed("COMPU-SCALE") {
			choice, err := parseTextChoice(source, field.Name, scale)
			if err != nil {
				return err
			}
			field.Choices = append(field.Choices, choice)
		}
		if defNode := citp.Child("COMPU-DEFAULT-VALUE"); defNode != nil {
			if vt := defNode.Child("VT"); vt != nil {
				s := vt.Text()
				field.DefaultLabel = &s
			}
		}
		if cpti := cmNode.Child("COMPU-PHYS-TO-INTERNAL"); cpti != nil {
			if defNode := cpti.Child("COMPU-DEFAULT-VALUE"); defNode != nil {
				if vStr := defNode.ChildText("V"); vStr != "" {
					if v, err := parseODXInt64(vStr); err == nil {
						field.DefaultRaw = &v
					}
				}
			}
		}
		return nil

	case "SCALE-LINEAR":
		citp := cmNode.Child("COMPU-INTERNAL-TO-PHYS")
		if citp == nil {
			return sourceError(source, invalidf("field %q: SCALE-LINEAR COMPU-METHOD requires COMPU-INTERNAL-TO-PHYS", field.Name))
		}
		scales := citp.Child("COMPU-SCALES").ChildrenNamed("COMPU-SCALE")
		if len(scales) == 0 {
			return sourceError(source, invalidf("field %q: SCALE-LINEAR COMPU-METHOD has no COMPU-SCALE entries", field.Name))
		}
		for _, scale := range scales {
			seg, err := parseScaleSegment(source, field.Name, scale, physType)
			if err != nil {
				return err
			}
			field.ScaleSegments = append(field.ScaleSegments, seg)
		}
		if defNode := citp.Child("COMPU-DEFAULT-VALUE"); defNode != nil {
			if vt := defNode.Child("VT"); vt != nil {
				s := vt.Text()
				field.DefaultLabel = &s
			}
		}
		return nil

	default:
		return sourceError(source, unsupportedf("field %q uses unsupported COMPU-METHOD category %q", field.Name, category))
	}
}

func parseLinearScale(source, name string, scale *xmldoc.Element, physType Encoding) (*LinearConversion, error) {
	coeffs := scale.Child("COMPU-RATIONAL-COEFFS")
	if coeffs == nil {
		return nil, sourceError(source, invalidf("field %q: LINEAR scale missing COMPU-RATIONAL-COEFFS", name))
	}
	nums := coeffs.Child("COMPU-NUMERATOR").ChildrenNamed("V")
	if len(nums) == 0 || len(nums) > 2 {
		return nil, sourceError(source, invalidf("field %q: LINEAR COMPU-NUMERATOR has %d coefficients, want 1 or 2", name, len(nums)))
	}
	offset, err := strconv.ParseFloat(nums[0].Text(), 64)
	if err != nil || math.IsNaN(offset) || math.IsInf(offset, 0) {
		return nil, sourceError(source, invalidf("field %q: invalid linear offset %q", name, nums[0].Text()))
	}
	factor := 0.0
	if len(nums) == 2 {
		factor, err = strconv.ParseFloat(nums[1].Text(), 64)
		if err != nil || math.IsNaN(factor) || math.IsInf(factor, 0) {
			return nil, sourceError(source, invalidf("field %q: invalid linear factor %q", name, nums[1].Text()))
		}
	}
	denom := 1.0
	denoms := coeffs.Child("COMPU-DENOMINATOR").ChildrenNamed("V")
	if len(denoms) > 1 {
		return nil, sourceError(source, invalidf("field %q: LINEAR COMPU-DENOMINATOR has %d coefficients, want at most 1", name, len(denoms)))
	}
	if len(denoms) == 1 {
		denom, err = strconv.ParseFloat(denoms[0].Text(), 64)
		if err != nil || math.IsNaN(denom) || math.IsInf(denom, 0) || denom == 0 {
			return nil, sourceError(source, invalidf("field %q: invalid linear denominator %q", name, denoms[0].Text()))
		}
	}
	conv := &LinearConversion{
		Scale:    factor / denom,
		Offset:   offset / denom,
		PhysType: physType,
	}
	if math.IsInf(conv.Scale, 0) || math.IsInf(conv.Offset, 0) {
		return nil, sourceError(source, unsupportedf("field %q: linear coefficients overflow float64", name))
	}
	if conv.LowerLimit, err = parseIntervalBound(source, name, scale.Child("LOWER-LIMIT")); err != nil {
		return nil, err
	}
	if conv.UpperLimit, err = parseIntervalBound(source, name, scale.Child("UPPER-LIMIT")); err != nil {
		return nil, err
	}
	if conv.LowerLimit != nil && conv.UpperLimit != nil && conv.LowerLimit.Value > conv.UpperLimit.Value {
		return nil, sourceError(source, invalidf("field %q: COMPU-SCALE lower limit exceeds upper limit", name))
	}
	if inv := scale.Child("COMPU-INVERSE-VALUE"); inv != nil {
		if vStr := inv.ChildText("V"); vStr != "" {
			v, err := strconv.ParseFloat(vStr, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, sourceError(source, invalidf("field %q: invalid COMPU-INVERSE-VALUE %q", name, vStr))
			}
			conv.InverseRaw = &v
		}
	}
	return conv, nil
}

func parseTextChoice(source, name string, scale *xmldoc.Element) (Choice, error) {
	cc := scale.Child("COMPU-CONST")
	if cc == nil || cc.Child("VT") == nil {
		return Choice{}, sourceError(source, invalidf("field %q: TEXTTABLE scale missing COMPU-CONST/VT", name))
	}
	label := cc.Child("VT").Text()
	lowNode := scale.Child("LOWER-LIMIT")
	highNode := scale.Child("UPPER-LIMIT")
	if lowNode == nil && highNode == nil {
		return Choice{}, sourceError(source, invalidf("field %q: TEXTTABLE scale %q missing limits", name, label))
	}

	parseChoiceBound := func(node *xmldoc.Element, isLower bool) (val int64, finite bool, err error) {
		if node == nil {
			return 0, false, nil
		}
		it := strings.TrimSpace(node.Attr("INTERVAL-TYPE"))
		if it == "INFINITE" {
			return 0, false, nil
		}
		open := false
		switch it {
		case "", "CLOSED":
		case "OPEN":
			open = true
		default:
			return 0, false, sourceError(source, invalidf("field %q: unknown TEXTTABLE INTERVAL-TYPE %q", name, it))
		}
		v, err := parseODXInt64(node.Text())
		if err != nil {
			return 0, false, sourceError(source, invalidf("field %q: invalid TEXTTABLE limit %q", name, node.Text()))
		}
		if open {
			if isLower {
				if v == math.MaxInt64 {
					return 0, false, sourceError(source, invalidf("field %q: open lower limit overflows int64", name))
				}
				v++
			} else {
				if v == math.MinInt64 {
					return 0, false, sourceError(source, invalidf("field %q: open upper limit underflows int64", name))
				}
				v--
			}
		}
		return v, true, nil
	}

	low, hasLow, err := parseChoiceBound(lowNode, true)
	if err != nil {
		return Choice{}, err
	}
	high, hasHigh, err := parseChoiceBound(highNode, false)
	if err != nil {
		return Choice{}, err
	}
	// When only one endpoint is declared (without INFINITE), ODX treats it as a
	// single-point interval unless the other was explicitly INFINITE.
	if lowNode != nil && highNode == nil && hasLow {
		high, hasHigh = low, true
	} else if highNode != nil && lowNode == nil && hasHigh {
		low, hasLow = high, true
	}
	if hasLow && hasHigh && low > high {
		return Choice{}, sourceError(source, invalidf("field %q: TEXTTABLE limits %d..%d are empty or reversed", name, low, high))
	}
	choice := Choice{
		Value:      low,
		UpperValue: high,
		HasLower:   hasLow,
		HasUpper:   hasHigh,
		Label:      label,
	}
	if inv := scale.Child("COMPU-INVERSE-VALUE"); inv != nil {
		if vStr := inv.ChildText("V"); vStr != "" {
			v, err := parseODXInt64(vStr)
			if err != nil {
				return Choice{}, sourceError(source, invalidf("field %q: invalid COMPU-INVERSE-VALUE %q", name, vStr))
			}
			choice.InverseRaw = &v
		}
	}
	return choice, nil
}

func parseScaleSegment(source, name string, scale *xmldoc.Element, physType Encoding) (ScaleSegment, error) {
	low, err := parseIntervalBound(source, name, scale.Child("LOWER-LIMIT"))
	if err != nil {
		return ScaleSegment{}, err
	}
	high, err := parseIntervalBound(source, name, scale.Child("UPPER-LIMIT"))
	if err != nil {
		return ScaleSegment{}, err
	}
	if low != nil && high != nil && low.Value > high.Value {
		return ScaleSegment{}, sourceError(source, invalidf("field %q: SCALE-LINEAR limits are reversed", name))
	}
	seg := ScaleSegment{LowerLimit: low, UpperLimit: high}
	if scale.Child("COMPU-RATIONAL-COEFFS") != nil {
		conv, err := parseLinearScale(source, name, scale, physType)
		if err != nil {
			return ScaleSegment{}, err
		}
		seg.Linear = conv
		return seg, nil
	}
	if cc := scale.Child("COMPU-CONST"); cc != nil && cc.Child("VT") != nil {
		s := cc.Child("VT").Text()
		seg.Label = &s
		if inv := scale.Child("COMPU-INVERSE-VALUE"); inv != nil {
			if vStr := inv.ChildText("V"); vStr != "" {
				v, err := parseODXInt64(vStr)
				if err != nil {
					return ScaleSegment{}, sourceError(source, invalidf("field %q: invalid COMPU-INVERSE-VALUE %q", name, vStr))
				}
				seg.InverseRaw = &v
			}
		}
		return seg, nil
	}
	return ScaleSegment{}, sourceError(source, invalidf("field %q: SCALE-LINEAR segment has neither COMPU-RATIONAL-COEFFS nor COMPU-CONST/VT", name))
}

func parseIntervalBound(source, name string, node *xmldoc.Element) (*IntervalBound, error) {
	if node == nil {
		return nil, nil
	}
	it := strings.TrimSpace(node.Attr("INTERVAL-TYPE"))
	if it == "INFINITE" {
		return nil, nil
	}
	open := false
	switch it {
	case "", "CLOSED":
	case "OPEN":
		open = true
	default:
		return nil, sourceError(source, invalidf("field %q: unknown INTERVAL-TYPE %q", name, it))
	}
	raw := node.Text()
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, sourceError(source, invalidf("field %q: invalid COMPU-SCALE limit %q", name, raw))
	}
	return &IntervalBound{Value: v, Open: open}, nil
}

func parseODXBool(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", raw)
	}
}

func parseODXInt64(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if v, err := strconv.ParseInt(raw, 0, 64); err == nil {
		return v, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < math.MinInt64 || f >= math.Exp2(63) {
		return 0, fmt.Errorf("invalid integer %q", raw)
	}
	return int64(f), nil
}

func parseODXUint64(raw string) (uint64, error) {
	raw = strings.TrimSpace(raw)
	if v, err := strconv.ParseUint(raw, 0, 64); err == nil {
		return v, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 0 || f >= math.Exp2(64) {
		return 0, fmt.Errorf("invalid unsigned integer %q", raw)
	}
	return uint64(f), nil
}

func encodeCodedConst(source, name string, dct parsedDCT, codedValue string, bitPos uint8) ([]byte, *uint64, error) {
	switch dct.encoding {
	case EncodingUnsigned:
		if dct.bitLength > 64 {
			return nil, nil, sourceError(source, unsupportedf("CODED-CONST %q width %d exceeds 64 bits", name, dct.bitLength))
		}
		v, err := parseODXUint64(codedValue)
		if err != nil {
			return nil, nil, sourceError(source, invalidf("CODED-CONST %q has invalid unsigned value %q", name, codedValue))
		}
		if dct.bitLength < 64 && v >= uint64(1)<<dct.bitLength {
			return nil, nil, sourceError(source, invalidf("CODED-CONST %q value %d does not fit %d bits", name, v, dct.bitLength))
		}
		if dct.bitMask != nil {
			v &= *dct.bitMask
		}
		return packBitsToBytes(v, dct.bitLength, bitPos, dct.byteOrder, true), &v, nil

	case EncodingSigned:
		if dct.bitLength > 64 {
			return nil, nil, sourceError(source, unsupportedf("CODED-CONST %q width %d exceeds 64 bits", name, dct.bitLength))
		}
		v, err := parseODXInt64(codedValue)
		if err != nil {
			return nil, nil, sourceError(source, invalidf("CODED-CONST %q has invalid signed value %q", name, codedValue))
		}
		var raw uint64
		if dct.bitLength == 64 {
			raw = uint64(v)
		} else {
			minV := -(int64(1) << (dct.bitLength - 1))
			maxV := (int64(1) << (dct.bitLength - 1)) - 1
			if v < minV || v > maxV {
				return nil, nil, sourceError(source, invalidf("CODED-CONST %q signed value %d does not fit %d bits", name, v, dct.bitLength))
			}
			raw = uint64(v) & ((uint64(1) << dct.bitLength) - 1)
		}
		if dct.bitMask != nil {
			raw &= *dct.bitMask
		}
		return packBitsToBytes(raw, dct.bitLength, bitPos, dct.byteOrder, true), &raw, nil

	case EncodingByteField:
		if bitPos != 0 || dct.bitLength%8 != 0 {
			return nil, nil, sourceError(source, unsupportedf("CODED-CONST %q bytefield must be byte-aligned", name))
		}
		b, err := decodeODXHexBytes(codedValue)
		if err != nil {
			return nil, nil, sourceError(source, invalidf("CODED-CONST %q has invalid hex bytefield %q", name, codedValue))
		}
		wantBytes := int(dct.bitLength / 8)
		if len(b) > wantBytes {
			return nil, nil, sourceError(source, invalidf("CODED-CONST %q hex value %q exceeds %d bytes", name, codedValue, wantBytes))
		}
		padded := make([]byte, wantBytes)
		copy(padded[wantBytes-len(b):], b)
		if dct.bitMask != nil {
			if wantBytes > 8 {
				return nil, nil, sourceError(source, unsupportedf("CODED-CONST %q BIT-MASK on bytefield > 64 bits is unsupported", name))
			}
			applyByteFieldMask(padded, *dct.bitMask)
		}
		var numPtr *uint64
		if wantBytes <= 8 {
			var v uint64
			for _, octet := range padded {
				v = (v << 8) | uint64(octet)
			}
			numPtr = &v
		}
		return padded, numPtr, nil

	case EncodingASCII, EncodingUTF8:
		if bitPos != 0 || dct.bitLength%8 != 0 {
			return nil, nil, sourceError(source, unsupportedf("CODED-CONST %q string must be byte-aligned", name))
		}
		b := []byte(codedValue)
		wantBytes := int(dct.bitLength / 8)
		if len(b) != wantBytes {
			return nil, nil, sourceError(source, invalidf("CODED-CONST %q string length %d does not match %d bytes", name, len(b), wantBytes))
		}
		return b, nil, nil

	default:
		return nil, nil, sourceError(source, unsupportedf("CODED-CONST %q encoding %s is unsupported", name, dct.encoding))
	}
}

func encodePhysConst(source string, field Field, physVal string) ([]byte, *uint64, error) {
	var val any = physVal
	if field.Encoding == EncodingUnsigned || field.Encoding == EncodingSigned || field.Encoding == EncodingFloat || field.Encoding == EncodingDouble {
		// If TEXTTABLE or SCALE-LINEAR defines a label matching physVal, keep
		// it as string; otherwise parse numerically.
		if len(field.Choices) == 0 && len(field.ScaleSegments) == 0 {
			if field.Encoding == EncodingFloat || field.Encoding == EncodingDouble || field.Conversion != nil {
				f, err := strconv.ParseFloat(strings.TrimSpace(physVal), 64)
				if err != nil {
					return nil, nil, sourceError(source, invalidf("PHYS-CONST %q has invalid numeric value %q", field.Name, physVal))
				}
				val = f
			} else if field.Encoding == EncodingSigned {
				i, err := parseODXInt64(physVal)
				if err != nil {
					return nil, nil, sourceError(source, invalidf("PHYS-CONST %q has invalid signed value %q", field.Name, physVal))
				}
				val = i
			} else {
				u, err := parseODXUint64(physVal)
				if err != nil {
					return nil, nil, sourceError(source, invalidf("PHYS-CONST %q has invalid unsigned value %q", field.Name, physVal))
				}
				val = u
			}
		}
	} else if field.Encoding == EncodingByteField {
		b, err := decodeODXHexBytes(physVal)
		if err != nil {
			return nil, nil, sourceError(source, invalidf("PHYS-CONST %q has invalid hex bytefield %q", field.Name, physVal))
		}
		val = b
	}
	byteLen := int((uint32(field.BitPosition) + field.BitLength + 7) / 8)
	buf := make([]byte, byteLen)
	tmpField := field
	tmpField.ByteOffset = 0
	if err := encodeFixedFieldInto(buf, tmpField, val); err != nil {
		return nil, nil, sourceError(source, fmt.Errorf("PHYS-CONST %q: %w", field.Name, err))
	}
	var numPtr *uint64
	if (field.Encoding == EncodingUnsigned || field.Encoding == EncodingSigned) && field.BitLength <= 64 {
		raw := unpackBitsFromBytes(buf, field.BitLength, field.BitPosition, field.ByteOrder, true)
		numPtr = &raw
	}
	return buf, numPtr, nil
}

func decodeODXHexBytes(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	if len(s)%2 != 0 {
		s = "0" + s
	}
	return hex.DecodeString(s)
}

func appendGroup(existing []Metadata, extra ...Metadata) []Metadata {
	out := make([]Metadata, 0, len(existing)+len(extra))
	out = append(out, existing...)
	out = append(out, extra...)
	return out
}

// collectDIDs builds the convenience Database.DIDs view for ReadDataByIdentifier
// (0x22) and WriteDataByIdentifier (0x2E) services declaring a fixed 16-bit
// data identifier at byte offset 1.
func collectDIDs(db *Database) {
	byID := make(map[uint16]*DID)
	for _, svc := range db.Services {
		if svc.Err != nil || svc.ServiceID == nil || (*svc.ServiceID != 0x22 && *svc.ServiceID != 0x2e) {
			continue
		}
		didID, ok := fixedServiceDID(svc)
		if !ok {
			continue
		}
		did := byID[didID]
		if did == nil {
			did = &DID{Identifier: didID, Name: svc.ShortName}
			byID[didID] = did
			idx := len(db.DIDs)
			db.DIDs = append(db.DIDs, did)
			db.didsByIdentifier[didID] = idx
			if did.Name != "" {
				if _, exists := db.didsByName[did.Name]; exists {
					db.didsByName[did.Name] = -1
				} else {
					db.didsByName[did.Name] = idx
				}
			}
		}
		if *svc.ServiceID == 0x22 {
			did.Read = append(did.Read, svc)
		} else {
			did.Write = append(did.Write, svc)
		}
	}
}

func fixedServiceDID(svc *Service) (uint16, bool) {
	if svc.Request == nil {
		return 0, false
	}
	// Request must declare a fixed, unmasked 16-bit parameter at byte 1 (bit 0).
	var reqDID *uint16
	for _, p := range svc.Request.Parameters {
		if p.Err != nil || p.BytePosition == nil || *p.BytePosition != 1 || p.BitPosition != 0 || p.BitLength != 16 {
			continue
		}
		if p.Kind != ParamCodedConst && p.Kind != ParamPhysConst {
			return 0, false
		}
		if p.BitMask != nil && (*p.BitMask&0xffff) != 0xffff {
			return 0, false
		}
		if len(p.RawBytes) != 2 {
			return 0, false
		}
		v := binary.BigEndian.Uint16(p.RawBytes)
		reqDID = &v
		break
	}
	if reqDID == nil {
		return 0, false
	}
	// Verify every positive response (if any) declares a consistent 16-bit DID
	// at byte 1..2 via either a matching unmasked constant or a
	// MATCHING-REQUEST-PARAM copying request bytes 1..2.
	for _, pr := range svc.PositiveResponses {
		if pr == nil {
			continue
		}
		matchedDID := false
		for _, p := range pr.Parameters {
			if p.Err != nil || p.BytePosition == nil || *p.BytePosition != 1 || p.BitPosition != 0 || p.BitLength != 16 {
				continue
			}
			switch p.Kind {
			case ParamMatchingRequest:
				if p.RequestBytePosition == nil || *p.RequestBytePosition != 1 {
					return 0, false
				}
				matchedDID = true
			case ParamCodedConst, ParamPhysConst:
				if p.BitMask != nil && (*p.BitMask&0xffff) != 0xffff {
					return 0, false
				}
				if len(p.RawBytes) != 2 || binary.BigEndian.Uint16(p.RawBytes) != *reqDID {
					return 0, false
				}
				matchedDID = true
			default:
				return 0, false
			}
		}
		if !matchedDID {
			return 0, false
		}
	}
	return *reqDID, true
}
