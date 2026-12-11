package cdd

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const maxRecordNesting = 256

// maxRecordItems bounds how many fields, field groups and shared-DID
// references one record may expand to, however often it reuses a shared DID.
const maxRecordItems = 1 << 18

func (resolver *resolver) resolveRecord(name string, instance, classTemplate *element, componentID string) (*Record, error) {
	dataProxy, err := resolver.dataProxy(classTemplate, componentID)
	if err != nil {
		return nil, err
	}
	if _, err := resolver.reference(dataProxy.attr("id"), "SHPROXY"); err != nil {
		return nil, err
	}
	var selected *element
	for _, container := range instance.childrenNamed("SIMPLECOMPCONT") {
		if container.attr("shproxyref") != dataProxy.attr("id") {
			continue
		}
		if selected != nil {
			return nil, sourceError(resolver.name, invalidf("multiple component containers for data proxy %q", dataProxy.attr("id")))
		}
		selected = container
	}
	if selected == nil {
		return nil, sourceError(resolver.name, invalidf("instance has no component container for data proxy %q", dataProxy.attr("id")))
	}
	fields, bitLength, maxBitLength, err := resolver.resolveFields(selected)
	if err != nil {
		return nil, err
	}
	record := &Record{
		Metadata: metadata(selected), Name: name,
		Length:    uint32((uint64(bitLength) + 7) / 8),
		MaxLength: uint32((uint64(maxBitLength) + 7) / 8), Fields: fields,
	}
	record.codec = compileRecordCodec(record)
	return record, nil
}

// dataProxy returns the proxy carrying one operation's data record. Only newer
// CANdela versions mark it with
// spec="didDataReference", so the proxy is identified by the request and
// response components it references instead.
func (resolver *resolver) dataProxy(classTemplate *element, componentID string) (*element, error) {
	var matched *element
	for _, proxy := range classTemplate.childrenNamed("SHPROXY") {
		if proxy.attr("dest") != "data" || proxy.attr("id") == "" {
			continue
		}
		for _, reference := range proxy.childrenNamed("PROXYCOMPREF") {
			if reference.attr("idref") != componentID {
				continue
			}
			if matched != nil {
				return nil, sourceError(resolver.name, invalidf("DCLTMPL %q has more than one data proxy", classTemplate.attr("id")))
			}
			matched = proxy
			break
		}
	}
	if matched == nil {
		return nil, sourceError(resolver.name, invalidf("DCLTMPL %q has no data proxy", classTemplate.attr("id")))
	}
	return matched, nil
}

func (resolver *resolver) resolveFields(container *element) ([]Field, uint32, uint32, error) {
	var fields []Field
	var offset uint64
	budget := maxRecordItems
	if err := resolver.appendFields(container, &fields, &offset, make(map[string]struct{}), 0, &budget); err != nil {
		return nil, 0, 0, err
	}
	maximum := offset
	if len(fields) > 0 {
		last := fields[len(fields)-1]
		maximum += uint64(last.MaxBitSize()) - uint64(last.BitSize())
	}
	if maximum > math.MaxUint32 {
		return nil, 0, 0, sourceError(resolver.name, unsupportedf("data record exceeds the supported bit length"))
	}
	return fields, uint32(offset), uint32(maximum), nil
}

func (resolver *resolver) appendFields(
	record *element,
	fields *[]Field,
	offset *uint64,
	activeReferences map[string]struct{},
	depth int,
	budget *int,
) error {
	if depth > maxRecordNesting {
		return sourceError(resolver.name, unsupportedf("data record exceeds the supported nesting depth of %d", maxRecordNesting))
	}
	for _, item := range record.children {
		switch item.name {
		case "NAME", "QUAL", "DESC":
			continue
		}
		if length := len(*fields); length > 0 && (*fields)[length-1].Variable != nil {
			return sourceError(resolver.name, unsupportedf("variable-length field %q is followed by %s", (*fields)[length-1].Name, item.name))
		}
		if err := resolver.spend(budget, 1); err != nil {
			return err
		}
		switch item.name {
		case "DATAOBJ":
			field, err := resolver.resolveField(item, uint32(*offset))
			if err != nil {
				return err
			}
			*fields = append(*fields, field)
			*offset += uint64(field.BitSize())
		case "GAPDATAOBJ":
			gap, err := strconv.ParseUint(item.attr("bl"), 10, 32)
			if err != nil {
				return sourceError(resolver.name, invalidf("GAPDATAOBJ has invalid bit length %q", item.attr("bl")))
			}
			if gap%8 != 0 || *offset%8 != 0 {
				return sourceError(resolver.name, unsupportedf("top-level GAPDATAOBJ is not byte-aligned"))
			}
			*offset += gap
		case "STRUCT":
			if err := resolver.spend(budget, len(item.children)); err != nil {
				return err
			}
			if err := resolver.appendBitfield(item, fields, offset); err != nil {
				return err
			}
		case "DIDDATAREF":
			reference := item.attr("didRef")
			shared := resolver.byID[reference]
			if shared == nil || shared.name != "DID" {
				return sourceError(resolver.name, invalidf("DIDDATAREF %q does not resolve", reference))
			}
			if _, active := activeReferences[reference]; active {
				return sourceError(resolver.name, invalidf("DIDDATAREF %q forms a reference cycle", reference))
			}
			structure := shared.child("STRUCTURE")
			if structure == nil {
				return sourceError(resolver.name, invalidf("shared DID %q has no STRUCTURE", reference))
			}
			start := len(*fields)
			activeReferences[reference] = struct{}{}
			err := resolver.appendFields(structure, fields, offset, activeReferences, depth+1, budget)
			delete(activeReferences, reference)
			if err != nil {
				return err
			}
			// Each field the reference expanded to gains two groups.
			if err := resolver.spend(budget, 2*(len(*fields)-start)); err != nil {
				return err
			}
			prependGroup((*fields)[start:], metadata(shared))
			prependGroup((*fields)[start:], metadata(item))
		default:
			return sourceError(resolver.name, unsupportedf("data record contains unsupported %s", item.name))
		}
		if *offset > math.MaxUint32 {
			return sourceError(resolver.name, unsupportedf("data record exceeds the supported bit length"))
		}
	}
	return nil
}

// spend takes items from a record's expansion budget, failing once it runs out.
func (resolver *resolver) spend(budget *int, items int) error {
	if *budget -= items; *budget < 0 {
		return sourceError(resolver.name, unsupportedf("data record expands to more than %d items", maxRecordItems))
	}
	return nil
}

func (resolver *resolver) resolveField(data *element, offset uint32) (Field, error) {
	name := data.childText("QUAL")
	if name == "" {
		return Field{}, sourceError(resolver.name, invalidf("DATAOBJ has no QUAL"))
	}
	return resolver.resolveFieldDatatype(data, name, offset)
}

func (resolver *resolver) resolveFieldDatatype(data *element, name string, offset uint32) (Field, error) {
	datatype := resolver.datatypes[data.attr("dtref")]
	if datatype == nil {
		return Field{}, sourceError(resolver.name, invalidf("field %q references unknown datatype %q", name, data.attr("dtref")))
	}
	if len(datatype.childrenNamed("CVALUETYPE")) > 1 || len(datatype.childrenNamed("COMP")) > 1 {
		return Field{}, sourceError(resolver.name, invalidf("field %q has ambiguous coded type or conversion declarations", name))
	}
	coded := datatype.child("CVALUETYPE")
	if coded == nil {
		return Field{}, sourceError(resolver.name, invalidf("datatype for field %q has no CVALUETYPE", name))
	}
	bitLength64, err := strconv.ParseUint(coded.attr("bl"), 10, 32)
	if err != nil || bitLength64 == 0 {
		return Field{}, sourceError(resolver.name, invalidf("field %q has invalid bit length %q", name, coded.attr("bl")))
	}
	bitLength := uint32(bitLength64)
	encoding := Encoding(coded.attr("enc"))
	switch encoding {
	case EncodingUnsigned, EncodingSigned, EncodingBCD, EncodingFloat, EncodingDouble, EncodingASCII, EncodingUTF:
	default:
		return Field{}, sourceError(resolver.name, unsupportedf("field %q uses unsupported encoding %q", name, encoding))
	}

	// A field quantity repeats the coded element: fixed-size text, serial
	// numbers, calibration blocks, and buffers whose length the ECU chooses. On
	// an atom the size bounds constrain the value rather than the repetition, so
	// they are not read here.
	count := uint32(1)
	var extent *Extent
	if coded.attr("qty") == "field" {
		minimum, minErr := strconv.ParseUint(coded.attr("minsz"), 10, 32)
		maximum, maxErr := strconv.ParseUint(coded.attr("maxsz"), 10, 32)
		switch {
		case minErr != nil || maxErr != nil || minimum > maximum:
			return Field{}, sourceError(resolver.name, invalidf("field %q has invalid size bounds %q to %q", name, coded.attr("minsz"), coded.attr("maxsz")))
		case maximum == 0:
			return Field{}, sourceError(resolver.name, invalidf("field %q is empty", name))
		case maximum > uint64(math.MaxUint32)/uint64(bitLength):
			return Field{}, sourceError(resolver.name, unsupportedf("field %q bit length overflows", name))
		}
		count = uint32(minimum)
		if minimum != maximum {
			extent = &Extent{MinCount: uint32(minimum), MaxCount: uint32(maximum)}
		}
	} else if quantity := coded.attr("qty"); quantity != "" && quantity != "atom" {
		return Field{}, sourceError(resolver.name, unsupportedf("field %q uses unsupported quantity %q", name, quantity))
	}

	var byteOrder binary.ByteOrder
	switch coded.attr("bo") {
	case "21":
		byteOrder = binary.BigEndian
	case "12":
		byteOrder = binary.LittleEndian
	default:
		return Field{}, sourceError(resolver.name, invalidf("field %q uses unknown byte order %q", name, coded.attr("bo")))
	}

	field := Field{
		Metadata:  metadata(data),
		Datatype:  metadata(datatype),
		Name:      name,
		BitOffset: offset,
		BitLength: bitLength,
		Count:     count,
		Variable:  extent,
		ByteOrder: byteOrder,
		Encoding:  encoding,
	}
	if physical := datatype.child("PVALUETYPE"); physical != nil {
		field.Unit = physical.childText("UNIT")
	}
	if comp := datatype.child("COMP"); comp != nil {
		field.Conversion, err = parseConversion(comp, encoding == EncodingSigned)
		if err != nil {
			return Field{}, sourceError(resolver.name, fmt.Errorf("field %q: %w", name, err))
		}
	} else if datatype.name == "LINCOMP" {
		return Field{}, sourceError(resolver.name, invalidf("field %q: LINCOMP has no COMP", name))
	}
	for _, textMap := range datatype.childrenNamed("TEXTMAP") {
		first, firstErr := parseBound(textMap.attr("s"))
		last, lastErr := parseBound(textMap.attr("e"))
		if firstErr != nil || lastErr != nil {
			return Field{}, sourceError(resolver.name, invalidf("field %q has an invalid choice range %q to %q", name, textMap.attr("s"), textMap.attr("e")))
		}
		// Text maps also label whole bands, such as reserved or unused ranges.
		// A band is presentation rather than a distinct value, and dropping it
		// leaves the exact labels of the same field intact.
		if first != last {
			continue
		}
		label := textMap.child("TEXT").childText("TUV")
		if label == "" {
			return Field{}, sourceError(resolver.name, invalidf("field %q contains a choice with no label", name))
		}
		field.Choices = append(field.Choices, Choice{Value: first, Label: label})
	}
	return field, nil
}

func parseBound(value string) (int64, error) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "(")
	value = strings.TrimSuffix(value, ")")
	return strconv.ParseInt(value, 10, 64)
}

func sourceError(source string, err error) error {
	if source == "" {
		source = "input"
	}
	return fmt.Errorf("cdd: %s: %w", source, err)
}

// definitionError classifies a definition problem as ErrInvalid or
// ErrUnsupported without adding the sentinel's text to its message.
type definitionError struct {
	kind error
	err  error
}

func (err *definitionError) Error() string   { return err.err.Error() }
func (err *definitionError) Unwrap() []error { return []error{err.kind, err.err} }

func invalidf(format string, args ...any) error {
	return &definitionError{kind: ErrInvalid, err: fmt.Errorf(format, args...)}
}

func unsupportedf(format string, args ...any) error {
	return &definitionError{kind: ErrUnsupported, err: fmt.Errorf(format, args...)}
}

func prependGroup(fields []Field, group Metadata) {
	for i := range fields {
		fields[i].Groups = append([]Metadata{group}, fields[i].Groups...)
	}
}
