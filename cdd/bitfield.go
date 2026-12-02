package cdd

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
)

// CANdelaStudio defines STRUCT children from the enclosing value's
// least-significant bit. Byte order applies to that entire value, not
// individual children. Top-level objects remain byte-aligned. Explicit and
// implicit gaps reserve space without constraining received bits; request
// padding starts at zero.
func (resolver *resolver) appendBitfield(node *element, fields *[]Field, offset *uint64) error {
	container, err := resolver.resolveFieldDatatype(node, "STRUCT", uint32(*offset))
	if err != nil {
		return err
	}
	datatype := resolver.datatypes[node.Attr("dtref")]
	if (datatype.Name != "IDENT" && datatype.Name != "TEXTTBL") || container.Conversion != nil || container.Variable != nil || container.BitSize()%8 != 0 || *offset%8 != 0 {
		return sourceError(resolver.name, unsupportedf("STRUCT requires a fixed, byte-aligned IDENT or TEXTTBL container"))
	}
	if *offset+uint64(container.BitSize()) > math.MaxUint32 {
		return sourceError(resolver.name, unsupportedf("STRUCT exceeds the supported record bit length"))
	}
	order := container.ByteOrder
	if datatype.Child("CVALUETYPE").Attr("qty") == "field" {
		if datatype.Name != "IDENT" {
			return sourceError(resolver.name, unsupportedf("STRUCT array containers require IDENT"))
		}
		if container.BitLength != 8 || (container.Encoding != EncodingUnsigned && container.Encoding != EncodingSigned && container.Encoding != EncodingASCII) {
			return sourceError(resolver.name, unsupportedf("STRUCT arrays other than one-byte integer/ASCII elements are unsupported"))
		}
		reverse, err := resolver.reverseBitfieldBytes(datatype)
		if err != nil {
			return sourceError(resolver.name, fmt.Errorf("STRUCT: %w", err))
		}
		order = binary.BigEndian
		if reverse {
			order = binary.LittleEndian
		}
	} else if container.BitLength > 64 || (container.Encoding != EncodingUnsigned && container.Encoding != EncodingSigned) {
		return sourceError(resolver.name, unsupportedf("STRUCT atomic containers require integers up to 64 bits"))
	}
	bitfield := &Bitfield{Datatype: container.Datatype, BitOffset: uint32(*offset), BitLength: container.BitSize(), ByteOrder: order}
	var position uint64
	start := len(*fields)
	for _, child := range node.Children {
		switch child.Name {
		case "NAME", "QUAL", "DESC":
		case "DATAOBJ":
			field, err := resolver.resolveField(child, uint32(position))
			if err != nil {
				return err
			}
			if field.Variable != nil || field.Count != 1 || resolver.datatypes[child.Attr("dtref")].Child("CVALUETYPE").Attr("qty") == "field" ||
				(field.Encoding != EncodingUnsigned && field.Encoding != EncodingSigned) || field.BitLength > 64 {
				return sourceError(resolver.name, unsupportedf("STRUCT child %q requires an atomic integer up to 64 bits", field.Name))
			}
			field.Bitfield = bitfield
			*fields = append(*fields, field)
			position += uint64(field.BitLength)
		case "GAPDATAOBJ":
			gap, err := strconv.ParseUint(child.Attr("bl"), 10, 32)
			if err != nil {
				return sourceError(resolver.name, invalidf("STRUCT gap has invalid bit length %q", child.Attr("bl")))
			}
			position += gap
		case "STRUCT":
			return sourceError(resolver.name, invalidf("nested STRUCT bitfields are prohibited"))
		default:
			return sourceError(resolver.name, unsupportedf("STRUCT contains unsupported %s", child.Name))
		}
		if position > uint64(bitfield.BitLength) {
			return sourceError(resolver.name, invalidf("STRUCT children exceed the enclosing datatype size"))
		}
	}
	prependGroup((*fields)[start:], metadata(node))
	*offset += uint64(bitfield.BitLength)
	return nil
}

// Attribute IDs are document-local. Within DEFATTS/DATATYPEATTS, ENUMDEF.QUAL
// identifies the behaviour; ENUM.attrref selects that declaration and ENUM.v
// overrides ENUMDEF.v.
func (resolver *resolver) reverseBitfieldBytes(datatype *element) (bool, error) {
	var declaration *element
	var candidates []*element
	if definitions := resolver.ecuDoc.Child("DEFATTS"); definitions != nil {
		for _, scope := range definitions.ChildrenNamed("DATATYPEATTS") {
			candidates = append(candidates, scope.Children...)
		}
	}
	for _, candidate := range candidates {
		switch candidate.ChildText("QUAL") {
		case "ReverseBitfieldBytes", "ReverseBitFieldBytes":
		default:
			continue
		}
		if declaration != nil || candidate.Name != "ENUMDEF" {
			return false, invalidf("ReverseBitFieldBytes declaration is ambiguous or not an enumeration")
		}
		var err error
		declaration, err = resolver.reference(candidate.Attr("id"), "ENUMDEF")
		if err != nil {
			return false, err
		}
	}
	var override *element
	for _, attribute := range datatype.Children {
		if attribute.Name != "ENUM" {
			if declaration != nil && attribute.Attr("attrref") == declaration.Attr("id") {
				return false, invalidf("ReverseBitFieldBytes requires an ENUM value")
			}
			continue
		}
		target, err := resolver.reference(attribute.Attr("attrref"), "ENUMDEF")
		if err != nil {
			return false, err
		}
		if target != declaration {
			continue
		}
		if override != nil {
			return false, invalidf("ReverseBitFieldBytes is repeated")
		}
		override = attribute
	}
	if declaration == nil {
		return false, nil
	}
	value := declaration.Attr("v")
	if override != nil {
		value = override.Attr("v")
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return false, invalidf("invalid ReverseBitFieldBytes value %q", value)
	}
	return number != 0, nil
}

func packedBit(field Field, bit uint32) (int, byte) {
	position := field.BitOffset + bit
	index := position / 8
	if field.Bitfield.ByteOrder == binary.BigEndian {
		index = field.Bitfield.BitLength/8 - 1 - index
	}
	return int(field.Bitfield.BitOffset/8 + index), byte(1 << (position % 8))
}

func readPacked(payload []byte, field Field) uint64 {
	var raw uint64
	for bit := uint32(0); bit < field.BitLength; bit++ {
		index, mask := packedBit(field, bit)
		if payload[index]&mask != 0 {
			raw |= uint64(1) << bit
		}
	}
	return raw
}

func writePacked(payload []byte, field Field, raw uint64) {
	for bit := uint32(0); bit < field.BitLength; bit++ {
		index, mask := packedBit(field, bit)
		payload[index] &^= mask
		if raw&(uint64(1)<<bit) != 0 {
			payload[index] |= mask
		}
	}
}
