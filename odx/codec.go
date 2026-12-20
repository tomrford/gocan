package odx

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tomrford/gocan/internal/scalar"
)

type recordConstant struct {
	param      Parameter
	byteOffset uint32
}

type recordCodec struct {
	fieldsByName map[string]struct{}
	constants    []recordConstant
	err          error
}

type messageCodec struct {
	items []layoutItem
	err   error
}

// CodecError reports why this record cannot be encoded or decoded without
// requiring a payload or values.
func (r *Record) CodecError() error {
	_, err := r.usableCodec()
	return err
}

func (r *Record) usableCodec() (*recordCodec, error) {
	if r == nil {
		return nil, errors.New("odx: record is nil")
	}
	if r.codec == nil {
		return nil, fmt.Errorf("odx: record %q has no resolved codec; obtain records from Document.Select", r.Name)
	}
	if r.codec.err != nil {
		return nil, fmt.Errorf("odx: record %q codec: %w", r.Name, r.codec.err)
	}
	return r.codec, nil
}

// CodecError reports why this message cannot be encoded or decoded.
func (m *Message) CodecError() error {
	if m == nil {
		return errors.New("odx: message is nil")
	}
	if m.Err != nil {
		return m.Err
	}
	if m.codec == nil {
		return fmt.Errorf("odx: message %q has no resolved codec; obtain messages from Document.Select", m.ShortName)
	}
	if m.codec.err != nil {
		return fmt.Errorf("odx: message %q codec: %w", m.ShortName, m.codec.err)
	}
	if m.Record != nil {
		return m.Record.CodecError()
	}
	return nil
}

func compileRecordCodec(record *Record, nonValues []layoutItem, prefixLen uint32, source string) *recordCodec {
	codec := &recordCodec{
		fieldsByName: make(map[string]struct{}, len(record.Fields)),
	}
	usedBits := make(map[uint32]byte)
	var hasVar bool
	var varStart uint32
	var varName string

	for i, field := range record.Fields {
		if field.Name == "" {
			codec.err = sourceError(source, invalidf("field %d has empty SHORT-NAME", i))
			return codec
		}
		if _, dup := codec.fieldsByName[field.Name]; dup {
			codec.err = sourceError(source, unsupportedf("field name %q is repeated", field.Name))
			return codec
		}
		codec.fieldsByName[field.Name] = struct{}{}
		if hasVar {
			codec.err = sourceError(source, unsupportedf("variable-length field %q is followed by %q", varName, field.Name))
			return codec
		}
		if err := validateField(source, field); err != nil {
			codec.err = err
			return codec
		}
		if field.Variable != nil {
			if i != len(record.Fields)-1 {
				codec.err = sourceError(source, unsupportedf("variable-length field %q must be the last field", field.Name))
				return codec
			}
			hasVar = true
			varStart = field.ByteOffset
			varName = field.Name
			continue
		}
		if err := markFieldBits(source, usedBits, field); err != nil {
			codec.err = err
			return codec
		}
	}

	// Process non-value items (interleaved constants, reserved padding, etc.)
	// located inside the record region (>= prefixLen).
	for _, item := range nonValues {
		p := item.param
		if p.BytePosition == nil || p.BitLength == 0 {
			continue
		}
		relOffset := *p.BytePosition - prefixLen
		relEnd := item.byteEnd - prefixLen
		if hasVar && (relOffset >= varStart || relEnd > varStart) {
			codec.err = sourceError(source, unsupportedf("variable-length field %q cannot overlap or precede parameter %q", varName, p.ShortName))
			return codec
		}
		switch p.Kind {
		case ParamCodedConst, ParamPhysConst, ParamNRCConst:
			codec.constants = append(codec.constants, recordConstant{param: p, byteOffset: relOffset})
		case ParamMatchingRequest:
			codec.err = sourceError(source, unsupportedf("record %q contains MATCHING-REQUEST-PARAM %q after data start", record.Name, p.ShortName))
			return codec
		}
		if err := markParamBits(source, usedBits, p, relOffset); err != nil {
			codec.err = err
			return codec
		}
	}

	// Also verify no fixed field extends past varStart.
	if hasVar {
		for _, field := range record.Fields {
			if field.Variable != nil {
				continue
			}
			_, maxEnd, _, err := fieldByteBounds(source, field)
			if err != nil {
				codec.err = err
				return codec
			}
			if maxEnd > varStart {
				codec.err = sourceError(source, invalidf("field %q overlaps variable-length field %q", field.Name, varName))
				return codec
			}
		}
	}
	return codec
}

func compileMessageCodec(msg *Message, items []layoutItem, source string) *messageCodec {
	mc := &messageCodec{items: items}
	usedBits := make(map[uint32]byte)
	var hasVar bool
	var varStart uint32
	var varName string

	for _, item := range items {
		if item.isValue {
			for _, f := range item.fields {
				if f.Variable != nil {
					if hasVar {
						mc.err = sourceError(source, unsupportedf("message %q has multiple variable-length fields (%q and %q)", msg.ShortName, varName, f.Name))
						return mc
					}
					hasVar = true
					varStart = f.ByteOffset
					varName = f.Name
					continue
				}
				if err := markFieldBits(source, usedBits, f); err != nil {
					mc.err = err
					return mc
				}
			}
			continue
		}
		p := item.param
		if p.BytePosition == nil || p.BitLength == 0 {
			continue
		}
		if err := markParamBits(source, usedBits, p, *p.BytePosition); err != nil {
			mc.err = err
			return mc
		}
	}

	if hasVar {
		for _, item := range items {
			if item.isValue {
				for _, f := range item.fields {
					if f.Variable != nil {
						continue
					}
					_, maxEnd, _, err := fieldByteBounds(source, f)
					if err != nil {
						mc.err = err
						return mc
					}
					if f.ByteOffset >= varStart || maxEnd > varStart {
						mc.err = sourceError(source, unsupportedf("variable-length field %q cannot overlap or precede field %q", varName, f.Name))
						return mc
					}
				}
				continue
			}
			if item.byteStart >= varStart || item.byteEnd > varStart {
				mc.err = sourceError(source, unsupportedf("variable-length field %q cannot overlap or precede parameter %q", varName, item.param.ShortName))
				return mc
			}
		}
	}
	return mc
}

func validateField(source string, field Field) error {
	if field.BitPosition > 7 {
		return sourceError(source, invalidf("field %q has invalid bit position %d", field.Name, field.BitPosition))
	}
	if field.Encoding == EncodingStructArray {
		if field.BitPosition != 0 {
			return sourceError(source, invalidf("field %q struct array must be byte-aligned", field.Name))
		}
		if field.ItemByteSize == 0 {
			return sourceError(source, invalidf("field %q struct array has zero item size", field.Name))
		}
		seen := make(map[string]struct{}, len(field.Elements))
		used := make(map[uint32]byte)
		for _, el := range field.Elements {
			if _, dup := seen[el.Name]; dup {
				return sourceError(source, unsupportedf("field %q repeated element name %q", field.Name, el.Name))
			}
			seen[el.Name] = struct{}{}
			if el.Variable != nil {
				return sourceError(source, unsupportedf("field %q item %q cannot be variable-length", field.Name, el.Name))
			}
			if err := validateField(source, el); err != nil {
				return err
			}
			if err := markFieldBits(source, used, el); err != nil {
				return err
			}
		}
		return nil
	}

	if field.Variable != nil {
		if field.BitPosition != 0 {
			return sourceError(source, invalidf("variable-length field %q must be byte-aligned", field.Name))
		}
		if field.Encoding == EncodingUnicode2 && (field.Variable.Min%2 != 0 || (!field.Variable.Unbounded && field.Variable.Max%2 != 0)) {
			return sourceError(source, invalidf("UTF-16 variable field %q requires even byte bounds", field.Name))
		}
		return nil
	}

	if _, err := checkedByteSpan(source, field.Name, field.BitPosition, field.BitLength); err != nil {
		return err
	}

	switch field.Encoding {
	case EncodingUnsigned, EncodingSigned:
		if field.BitLength == 0 || field.BitLength > 64 {
			return sourceError(source, unsupportedf("field %q integer width %d is outside 1..64 bits", field.Name, field.BitLength))
		}
	case EncodingFloat:
		if field.BitLength != 32 {
			return sourceError(source, invalidf("field %q A_FLOAT32 requires 32 bits, got %d", field.Name, field.BitLength))
		}
	case EncodingDouble:
		if field.BitLength != 64 {
			return sourceError(source, invalidf("field %q A_FLOAT64 requires 64 bits, got %d", field.Name, field.BitLength))
		}
	case EncodingASCII, EncodingUTF8, EncodingByteField:
		if field.BitPosition != 0 || field.BitLength%8 != 0 {
			return sourceError(source, unsupportedf("field %q (%s) must be byte-aligned", field.Name, field.Encoding))
		}
		if field.BitMask != nil && (field.Encoding != EncodingByteField || field.BitLength > 64) {
			return sourceError(source, unsupportedf("field %q BIT-MASK on %s (%d bits) is unsupported", field.Name, field.Encoding, field.BitLength))
		}
	case EncodingUnicode2:
		if field.BitPosition != 0 || field.BitLength%16 != 0 {
			return sourceError(source, invalidf("field %q A_UNICODE2STRING must be 16-bit aligned", field.Name))
		}
	default:
		return sourceError(source, unsupportedf("field %q uses unsupported encoding %q", field.Name, field.Encoding))
	}

	if field.Conversion != nil {
		if field.Encoding != EncodingUnsigned && field.Encoding != EncodingSigned && field.Encoding != EncodingFloat && field.Encoding != EncodingDouble {
			return sourceError(source, unsupportedf("field %q linear conversion requires a numeric encoding", field.Name))
		}
		if field.Conversion.Scale == 0 && field.Conversion.InverseRaw == nil {
			return sourceError(source, unsupportedf("field %q zero-factor linear conversion requires COMPU-INVERSE-VALUE", field.Name))
		}
	}
	if len(field.Choices) > 0 && field.Encoding != EncodingUnsigned && field.Encoding != EncodingSigned {
		return sourceError(source, unsupportedf("field %q TEXTTABLE requires an integer encoding", field.Name))
	}
	if len(field.ScaleSegments) > 0 && field.Encoding != EncodingUnsigned && field.Encoding != EncodingSigned {
		return sourceError(source, unsupportedf("field %q SCALE-LINEAR requires an integer encoding", field.Name))
	}
	return nil
}

func markFieldBits(source string, used map[uint32]byte, f Field) error {
	if f.Encoding == EncodingStructArray {
		total64 := uint64(f.ItemCount) * uint64(f.ItemByteSize)
		if _, err := checkedLayoutByte(source, f.Name, uint64(f.ByteOffset)+total64); err != nil {
			return err
		}
		return claimFullBytes(source, used, f.ByteOffset, uint32(total64), f.Name)
	}
	isNumeric := f.Encoding == EncodingUnsigned || f.Encoding == EncodingSigned || f.Encoding == EncodingFloat || f.Encoding == EncodingDouble
	if !isNumeric && f.BitMask == nil && f.BitPosition == 0 && f.BitLength%8 == 0 {
		byteLen := f.BitLength / 8
		if _, err := checkedLayoutByte(source, f.Name, uint64(f.ByteOffset)+uint64(byteLen)); err != nil {
			return err
		}
		return claimFullBytes(source, used, f.ByteOffset, byteLen, f.Name)
	}
	mask := fieldBitMask(f)
	return claimMask(source, used, f.ByteOffset, mask, f.Name)
}

func markParamBits(source string, used map[uint32]byte, p Parameter, byteOffset uint32) error {
	span, err := checkedByteSpan(source, p.ShortName, p.BitPosition, p.BitLength)
	if err != nil {
		return err
	}
	if _, err := checkedLayoutByte(source, p.ShortName, uint64(byteOffset)+uint64(span)); err != nil {
		return err
	}
	if p.BitMask == nil && p.BitPosition == 0 && p.BitLength%8 == 0 {
		return claimFullBytes(source, used, byteOffset, span, p.ShortName)
	}
	mask := paramBitMask(p)
	return claimMask(source, used, byteOffset, mask, p.ShortName)
}

func claimFullBytes(source string, used map[uint32]byte, byteOffset, count uint32, name string) error {
	for i := uint32(0); i < count; i++ {
		pos := byteOffset + i
		if used[pos] != 0 {
			return sourceError(source, invalidf("parameter %q overlaps another parameter at byte %d", name, pos))
		}
		used[pos] = 0xff
	}
	return nil
}

func fieldBitMask(f Field) []byte {
	isNumeric := f.Encoding == EncodingUnsigned || f.Encoding == EncodingSigned || f.Encoding == EncodingFloat || f.Encoding == EncodingDouble
	if f.BitMask != nil && f.BitLength <= 64 {
		return packBitsToBytes(*f.BitMask, f.BitLength, f.BitPosition, f.ByteOrder, isNumeric)
	}
	return bitUsageMask(f.BitLength, f.BitPosition, f.ByteOrder, isNumeric)
}

func paramBitMask(p Parameter) []byte {
	isNumeric := p.Encoding == EncodingUnsigned || p.Encoding == EncodingSigned || p.Encoding == EncodingFloat || p.Encoding == EncodingDouble
	order := p.ByteOrder
	if order == nil {
		order = binary.BigEndian
	}
	if p.BitMask != nil && p.BitLength <= 64 {
		return packBitsToBytes(*p.BitMask, p.BitLength, p.BitPosition, order, isNumeric)
	}
	return bitUsageMask(p.BitLength, p.BitPosition, order, isNumeric)
}

func applyByteFieldMask(b []byte, mask uint64) {
	// Mask is applied aligned to the least-significant bytes (big-endian bytefield).
	for i := len(b) - 1; i >= 0; i-- {
		shift := uint((len(b) - 1 - i) * 8)
		if shift >= 64 {
			b[i] = 0
		} else {
			b[i] &= byte(mask >> shift)
		}
	}
}

func byteFieldMaskBytes(byteLen int, mask uint64) []byte {
	out := make([]byte, byteLen)
	for i := byteLen - 1; i >= 0; i-- {
		shift := uint((byteLen - 1 - i) * 8)
		if shift < 64 {
			out[i] = byte(mask >> shift)
		}
	}
	return out
}

func claimMask(source string, used map[uint32]byte, byteOffset uint32, mask []byte, name string) error {
	for i, m := range mask {
		pos := byteOffset + uint32(i)
		if used[pos]&m != 0 {
			return sourceError(source, invalidf("parameter %q overlaps another parameter at byte %d", name, pos))
		}
		used[pos] |= m
	}
	return nil
}

// bitUsageMask returns the byte slice of bits occupied by a field of bitLength
// starting at bitPos per ASAM MCD-2D 7.3.6.3/7.3.6.4.
func bitUsageMask(bitLength uint32, bitPos uint8, order binary.ByteOrder, isNumeric bool) []byte {
	byteLen := int((uint32(bitPos) + bitLength + 7) / 8)
	mask := make([]byte, byteLen)
	for b := uint32(0); b < bitLength; b++ {
		bitIdx := uint32(bitPos) + b
		// Big-endian byte index from the right (LSB of last byte is bit 0).
		beByte := byteLen - 1 - int(bitIdx/8)
		mask[beByte] |= 1 << (bitIdx % 8)
	}
	if isNumeric && order == binary.LittleEndian {
		reverseBytes(mask)
	}
	return mask
}

// packBitsToBytes packs up to 64 bits of raw into a wire byte slice following
// ASAM MCD-2D 7.3.6.4: shift left by bitPos in big-endian byte layout, then
// reverse the byte slice for little-endian numeric types.
func packBitsToBytes(raw uint64, bitLength uint32, bitPos uint8, order binary.ByteOrder, isNumeric bool) []byte {
	byteLen := int((uint32(bitPos) + bitLength + 7) / 8)
	out := make([]byte, byteLen)
	for b := uint32(0); b < bitLength; b++ {
		if raw&(uint64(1)<<b) == 0 {
			continue
		}
		bitIdx := uint32(bitPos) + b
		beByte := byteLen - 1 - int(bitIdx/8)
		out[beByte] |= 1 << (bitIdx % 8)
	}
	if isNumeric && order == binary.LittleEndian {
		reverseBytes(out)
	}
	return out
}

// unpackBitsFromBytes extracts up to 64 bits from wire bytes following ASAM
// MCD-2D 7.3.6.3: reverse the byte slice first for little-endian numeric types,
// then read bitLength bits starting at bitPos from the LSB of the last byte.
func unpackBitsFromBytes(src []byte, bitLength uint32, bitPos uint8, order binary.ByteOrder, isNumeric bool) uint64 {
	byteLen := int((uint32(bitPos) + bitLength + 7) / 8)
	buf := src[:byteLen]
	var tmp [16]byte
	if isNumeric && order == binary.LittleEndian {
		copy(tmp[:byteLen], buf)
		reverseBytes(tmp[:byteLen])
		buf = tmp[:byteLen]
	}
	var raw uint64
	for b := uint32(0); b < bitLength; b++ {
		bitIdx := uint32(bitPos) + b
		beByte := byteLen - 1 - int(bitIdx/8)
		if buf[beByte]&(1<<(bitIdx%8)) != 0 {
			raw |= uint64(1) << b
		}
	}
	return raw
}

func reverseBytes(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}

// Encode encodes values into a data record payload (excluding Message.PrefixLength).
func (r *Record) Encode(values Values) ([]byte, error) {
	codec, err := r.usableCodec()
	if err != nil {
		return nil, err
	}
	for name := range values {
		if _, ok := codec.fieldsByName[name]; !ok {
			return nil, fmt.Errorf("odx: record %q has no field %q", r.Name, name)
		}
	}
	buf := make([]byte, r.Length)
	for _, rc := range codec.constants {
		if err := writeParamConstInto(buf, rc.param, rc.byteOffset, r.Name); err != nil {
			return nil, err
		}
	}
	for i, field := range r.Fields {
		val, ok := values[field.Name]
		if !ok {
			if field.PhysicalDefault != nil {
				val, err = parsePhysicalDefault(field, *field.PhysicalDefault)
				if err != nil {
					return nil, fmt.Errorf("odx: record %q default for %q: %w", r.Name, field.Name, err)
				}
			} else {
				return nil, fmt.Errorf("odx: record %q requires field %q", r.Name, field.Name)
			}
		}
		isLast := i == len(r.Fields)-1
		buf, err = encodeFieldInto(buf, field, val, isLast)
		if err != nil {
			return nil, fmt.Errorf("odx: encode field %q: %w", field.Name, err)
		}
	}
	return buf, nil
}

// Decode decodes a data record payload (excluding Message.PrefixLength) into
// physical values.
func (r *Record) Decode(payload []byte) (Values, error) {
	codec, err := r.usableCodec()
	if err != nil {
		return nil, err
	}
	if len(payload) < int(r.Length) {
		return nil, fmt.Errorf("odx: record %q payload length %d is shorter than minimum %d", r.Name, len(payload), r.Length)
	}
	if !r.Unbounded && len(payload) > int(r.MaxLength) {
		return nil, fmt.Errorf("odx: record %q payload length %d exceeds maximum %d", r.Name, len(payload), r.MaxLength)
	}
	for _, rc := range codec.constants {
		if err := validateParamConstIn(payload, rc.param, rc.byteOffset, r.Name); err != nil {
			return nil, err
		}
	}
	values := make(Values, len(r.Fields))
	for i, field := range r.Fields {
		val, nextPos, err := decodeFieldFrom(payload, field)
		if err != nil {
			return nil, fmt.Errorf("odx: decode field %q: %w", field.Name, err)
		}
		if field.Variable != nil && i == len(r.Fields)-1 && nextPos != len(payload) {
			return nil, fmt.Errorf("odx: decode field %q: %d unexpected trailing bytes after terminator", field.Name, len(payload)-nextPos)
		}
		values[field.Name] = val
	}
	return values, nil
}

func writeParamConstInto(buf []byte, p Parameter, byteOffset uint32, ownerName string) error {
	pos := int(byteOffset)
	switch p.Kind {
	case ParamCodedConst, ParamPhysConst:
		mask := paramBitMask(p)
		for i := range p.RawBytes {
			buf[pos+i] = (buf[pos+i] &^ mask[i]) | (p.RawBytes[i] & mask[i])
		}
		return nil
	case ParamNRCConst:
		if len(p.AllowedRawBytes) != 1 {
			return fmt.Errorf("odx: %q NRC-CONST %q allows %d codes and cannot be encoded unambiguously", ownerName, p.ShortName, len(p.AllowedRawBytes))
		}
		mask := paramBitMask(p)
		raw := p.AllowedRawBytes[0]
		for i := range raw {
			buf[pos+i] = (buf[pos+i] &^ mask[i]) | (raw[i] & mask[i])
		}
		return nil
	default:
		return nil
	}
}

func validateParamConstIn(pdu []byte, p Parameter, byteOffset uint32, ownerName string) error {
	pos := int(byteOffset)
	switch p.Kind {
	case ParamCodedConst, ParamPhysConst:
		if len(pdu) < pos+len(p.RawBytes) {
			return fmt.Errorf("odx: %q PDU length %d is too short for constant %q", ownerName, len(pdu), p.ShortName)
		}
		mask := paramBitMask(p)
		for i := range p.RawBytes {
			if (pdu[pos+i] & mask[i]) != (p.RawBytes[i] & mask[i]) {
				return fmt.Errorf("odx: %q constant %q mismatch at byte %d: got %#02x, want %#02x",
					ownerName, p.ShortName, pos+i, pdu[pos+i]&mask[i], p.RawBytes[i]&mask[i])
			}
		}
		return nil
	case ParamNRCConst:
		if len(p.AllowedRawBytes) == 0 {
			return fmt.Errorf("odx: %q NRC-CONST %q declares no allowed values", ownerName, p.ShortName)
		}
		need := len(p.AllowedRawBytes[0])
		if len(pdu) < pos+need {
			return fmt.Errorf("odx: %q PDU length %d is too short for NRC-CONST %q", ownerName, len(pdu), p.ShortName)
		}
		mask := paramBitMask(p)
		for _, allowed := range p.AllowedRawBytes {
			match := true
			for i := range allowed {
				if (pdu[pos+i] & mask[i]) != (allowed[i] & mask[i]) {
					match = false
					break
				}
			}
			if match {
				return nil
			}
		}
		return fmt.Errorf("odx: %q NRC-CONST %q value %x is not in allowed set", ownerName, p.ShortName, pdu[pos:pos+need])
	default:
		return nil
	}
}

// Encode encodes values into a complete UDS PDU (including leading constant
// bytes). Use EncodeWithRequest when the message contains MATCHING-REQUEST-PARAMs.
func (m *Message) Encode(values Values) ([]byte, error) {
	return m.EncodeWithRequest(values, nil)
}

// EncodeWithRequest encodes values into a complete UDS PDU, copying bytes for
// any MATCHING-REQUEST-PARAM from request.
func (m *Message) EncodeWithRequest(values Values, request []byte) ([]byte, error) {
	if err := m.CodecError(); err != nil {
		return nil, err
	}
	// Encode record first (validates field names and produces the post-prefix payload).
	var recordBytes []byte
	if m.Record != nil {
		var err error
		recordBytes, err = m.Record.Encode(values)
		if err != nil {
			return nil, err
		}
	} else if len(values) > 0 {
		for k := range values {
			return nil, fmt.Errorf("odx: message %q has no field %q", m.ShortName, k)
		}
	}

	totalLen := int(m.PrefixLength) + len(recordBytes)
	for _, item := range m.codec.items {
		if !item.isValue && int(item.byteEnd) > totalLen {
			totalLen = int(item.byteEnd)
		}
	}
	pdu := make([]byte, totalLen)
	if len(recordBytes) > 0 {
		copy(pdu[m.PrefixLength:], recordBytes)
	}

	for _, item := range m.codec.items {
		if item.isValue {
			continue
		}
		p := item.param
		if p.BytePosition == nil {
			continue
		}
		pos := int(*p.BytePosition)
		switch p.Kind {
		case ParamCodedConst, ParamPhysConst, ParamNRCConst:
			if err := writeParamConstInto(pdu, p, *p.BytePosition, m.ShortName); err != nil {
				return nil, err
			}
		case ParamMatchingRequest:
			if request == nil {
				return nil, fmt.Errorf("odx: message %q MATCHING-REQUEST-PARAM %q requires triggering request bytes", m.ShortName, p.ShortName)
			}
			reqPos := int(*p.RequestBytePosition)
			n := int(p.BitLength / 8)
			if len(request) < reqPos+n {
				return nil, fmt.Errorf("odx: triggering request length %d is too short for MATCHING-REQUEST-PARAM %q (need %d)", len(request), p.ShortName, reqPos+n)
			}
			copy(pdu[pos:pos+n], request[reqPos:reqPos+n])
		case ParamReserved:
			// Already zero-initialized.
		}
	}
	return pdu, nil
}

// Decode decodes a complete UDS PDU into physical field values, validating all
// CODED-CONST and PHYS-CONST bytes.
func (m *Message) Decode(pdu []byte) (Values, error) {
	return m.DecodeWithRequest(pdu, nil)
}

// DecodeWithRequest decodes a complete UDS PDU into physical field values,
// validating constant bytes and (when request is non-nil) MATCHING-REQUEST-PARAMs.
func (m *Message) DecodeWithRequest(pdu []byte, request []byte) (Values, error) {
	if err := m.CodecError(); err != nil {
		return nil, err
	}
	if len(pdu) < int(m.PrefixLength) {
		return nil, fmt.Errorf("odx: message %q PDU length %d is shorter than prefix length %d", m.ShortName, len(pdu), m.PrefixLength)
	}
	for _, item := range m.codec.items {
		if item.isValue {
			continue
		}
		p := item.param
		if p.BytePosition == nil {
			continue
		}
		pos := int(*p.BytePosition)
		switch p.Kind {
		case ParamCodedConst, ParamPhysConst, ParamNRCConst:
			if err := validateParamConstIn(pdu, p, *p.BytePosition, m.ShortName); err != nil {
				return nil, err
			}
		case ParamMatchingRequest:
			n := int(p.BitLength / 8)
			if len(pdu) < pos+n {
				return nil, fmt.Errorf("odx: message %q PDU length %d is too short for MATCHING-REQUEST-PARAM %q", m.ShortName, len(pdu), p.ShortName)
			}
			if request != nil {
				reqPos := int(*p.RequestBytePosition)
				if len(request) < reqPos+n {
					return nil, fmt.Errorf("odx: triggering request length %d is too short for MATCHING-REQUEST-PARAM %q", len(request), p.ShortName)
				}
				if !bytes.Equal(pdu[pos:pos+n], request[reqPos:reqPos+n]) {
					return nil, fmt.Errorf("odx: message %q MATCHING-REQUEST-PARAM %q mismatch: got %x, want %x",
						m.ShortName, p.ShortName, pdu[pos:pos+n], request[reqPos:reqPos+n])
				}
			}
		case ParamReserved:
			byteLen := int((uint32(p.BitPosition) + p.BitLength + 7) / 8)
			if len(pdu) < pos+byteLen {
				return nil, fmt.Errorf("odx: message %q PDU length %d is too short for RESERVED %q", m.ShortName, len(pdu), p.ShortName)
			}
		}
	}
	if m.Record == nil {
		var maxEnd int
		for _, item := range m.codec.items {
			if int(item.byteEnd) > maxEnd {
				maxEnd = int(item.byteEnd)
			}
		}
		if len(pdu) != maxEnd {
			return nil, fmt.Errorf("odx: message %q PDU length %d, want %d", m.ShortName, len(pdu), maxEnd)
		}
		return Values{}, nil
	}
	return m.Record.Decode(pdu[m.PrefixLength:])
}

// DecodeResponse decodes pdu against the first matching positive response of s.
func (s *Service) DecodeResponse(pdu []byte) (*Message, Values, error) {
	return s.DecodeResponseWithRequest(pdu, nil)
}

// DecodeResponseWithRequest decodes pdu against the first matching positive
// response of s, validating any MATCHING-REQUEST-PARAMs against request.
func (s *Service) DecodeResponseWithRequest(pdu, request []byte) (*Message, Values, error) {
	if s == nil {
		return nil, nil, errors.New("odx: service is nil")
	}
	if len(s.PositiveResponses) == 0 {
		return nil, nil, fmt.Errorf("odx: service %q declares no positive responses", s.ShortName)
	}
	var lastErr error
	for _, pr := range s.PositiveResponses {
		vals, err := pr.DecodeWithRequest(pdu, request)
		if err == nil {
			return pr, vals, nil
		}
		lastErr = err
	}
	return nil, nil, fmt.Errorf("odx: service %q: no positive response matched PDU: %w", s.ShortName, lastErr)
}

func parsePhysicalDefault(field Field, raw string) (any, error) {
	switch field.Encoding {
	case EncodingASCII, EncodingUTF8, EncodingUnicode2:
		return raw, nil
	case EncodingByteField:
		return decodeODXHexBytes(raw)
	case EncodingFloat, EncodingDouble:
		return strconv.ParseFloat(strings.TrimSpace(raw), 64)
	case EncodingUnsigned, EncodingSigned:
		if len(field.Choices) > 0 || len(field.ScaleSegments) > 0 {
			// Check if raw matches a choice or segment label.
			for _, c := range field.Choices {
				if c.Label == raw {
					return raw, nil
				}
			}
			for _, seg := range field.ScaleSegments {
				if seg.Label != nil && *seg.Label == raw {
					return raw, nil
				}
			}
		}
		if field.Conversion != nil || len(field.ScaleSegments) > 0 {
			return strconv.ParseFloat(strings.TrimSpace(raw), 64)
		}
		if field.Encoding == EncodingSigned {
			return parseODXInt64(raw)
		}
		return parseODXUint64(raw)
	default:
		return nil, fmt.Errorf("physical default not supported for %s", field.Encoding)
	}
}

func encodeFieldInto(buf []byte, field Field, value any, isEndOfPDU bool) ([]byte, error) {
	if field.Encoding == EncodingStructArray {
		return encodeStructArrayInto(buf, field, value)
	}
	if field.Variable != nil {
		return encodeVariableFieldInto(buf, field, value, isEndOfPDU)
	}
	end := int(field.ByteOffset) + int((uint32(field.BitPosition)+field.BitLength+7)/8)
	if len(buf) < end {
		buf = append(buf, make([]byte, end-len(buf))...)
	}
	if err := encodeFixedFieldInto(buf, field, value); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeStructArrayInto(buf []byte, field Field, value any) ([]byte, error) {
	items, err := toValuesSlice(value)
	if err != nil {
		return nil, err
	}
	if field.Variable != nil {
		if uint32(len(items)) < field.Variable.Min {
			return nil, fmt.Errorf("has %d items, want at least %d", len(items), field.Variable.Min)
		}
		if !field.Variable.Unbounded && uint32(len(items)) > field.Variable.Max {
			return nil, fmt.Errorf("has %d items, want at most %d", len(items), field.Variable.Max)
		}
	} else if uint32(len(items)) != field.ItemCount {
		return nil, fmt.Errorf("has %d items, want %d", len(items), field.ItemCount)
	}

	itemSize := int(field.ItemByteSize)
	start := int(field.ByteOffset)
	need := start + len(items)*itemSize
	if len(buf) < need {
		buf = append(buf, make([]byte, need-len(buf))...)
	}
	elemNames := make(map[string]struct{}, len(field.Elements))
	for _, el := range field.Elements {
		elemNames[el.Name] = struct{}{}
	}
	for idx, item := range items {
		for k := range item {
			if _, ok := elemNames[k]; !ok {
				return nil, fmt.Errorf("item %d has unknown field %q", idx, k)
			}
		}
		slice := buf[start+idx*itemSize : start+(idx+1)*itemSize]
		for _, el := range field.Elements {
			v, ok := item[el.Name]
			if !ok {
				if el.PhysicalDefault != nil {
					var defErr error
					v, defErr = parsePhysicalDefault(el, *el.PhysicalDefault)
					if defErr != nil {
						return nil, fmt.Errorf("item %d field %q default: %w", idx, el.Name, defErr)
					}
				} else {
					return nil, fmt.Errorf("item %d requires field %q", idx, el.Name)
				}
			}
			if err := encodeFixedFieldInto(slice, el, v); err != nil {
				return nil, fmt.Errorf("item %d field %q: %w", idx, el.Name, err)
			}
		}
	}
	return buf, nil
}

func toValuesSlice(v any) ([]Values, error) {
	switch s := v.(type) {
	case []Values:
		return s, nil
	case []map[string]any:
		out := make([]Values, len(s))
		for i, m := range s {
			out[i] = Values(m)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("struct array value has type %T, want []odx.Values", v)
	}
}

func encodeVariableFieldInto(buf []byte, field Field, value any, isEndOfPDU bool) ([]byte, error) {
	raw, err := encodeBytesOrString(field, value)
	if err != nil {
		return nil, err
	}
	n := uint32(len(raw))
	if n < field.Variable.Min {
		return nil, fmt.Errorf("length %d is shorter than MIN-LENGTH %d", n, field.Variable.Min)
	}
	if !field.Variable.Unbounded && n > field.Variable.Max {
		return nil, fmt.Errorf("length %d exceeds MAX-LENGTH %d", n, field.Variable.Max)
	}
	term := terminationSeq(field)
	if len(term) > 0 {
		// Reject values containing an aligned terminator at or after MIN-LENGTH,
		// since decoding would terminate early and fail to round-trip.
		for search := int(field.Variable.Min); search+len(term) <= len(raw); {
			idx := bytes.Index(raw[search:], term)
			if idx < 0 {
				break
			}
			pos := search + idx
			if pos%len(term) == 0 {
				return nil, fmt.Errorf("value contains %s terminator at byte %d", field.Termination, pos)
			}
			search = pos + 1
		}
	}
	needTerm := len(term) > 0 && !isEndOfPDU && (field.Variable.Unbounded || n < field.Variable.Max)
	end := int(field.ByteOffset) + len(raw)
	if needTerm {
		end += len(term)
	}
	if len(buf) < end {
		buf = append(buf, make([]byte, end-len(buf))...)
	}
	copy(buf[field.ByteOffset:], raw)
	if needTerm {
		copy(buf[int(field.ByteOffset)+len(raw):], term)
	}
	return buf, nil
}

func encodeFixedFieldInto(buf []byte, field Field, value any) error {
	switch field.Encoding {
	case EncodingASCII, EncodingUTF8, EncodingUnicode2, EncodingByteField:
		raw, err := encodeBytesOrString(field, value)
		if err != nil {
			return err
		}
		want := int(field.BitLength / 8)
		if len(raw) != want {
			return fmt.Errorf("length %d bytes, want %d bytes", len(raw), want)
		}
		if field.Encoding == EncodingByteField && field.BitMask != nil {
			masked := append([]byte(nil), raw...)
			applyByteFieldMask(masked, *field.BitMask)
			mask := byteFieldMaskBytes(want, *field.BitMask)
			for i := range masked {
				idx := int(field.ByteOffset) + i
				buf[idx] = (buf[idx] &^ mask[i]) | (masked[i] & mask[i])
			}
			return nil
		}
		copy(buf[field.ByteOffset:int(field.ByteOffset)+want], raw)
		return nil

	case EncodingFloat, EncodingDouble:
		f, err := encodeFloatPhysical(field, value)
		if err != nil {
			return err
		}
		var bits uint64
		if field.Encoding == EncodingFloat {
			bits = uint64(math.Float32bits(float32(f)))
		} else {
			bits = math.Float64bits(f)
		}
		writeBitsInto(buf, field.ByteOffset, bits, field.BitLength, field.BitPosition, field.ByteOrder, nil)
		return nil

	case EncodingUnsigned, EncodingSigned:
		raw, err := encodeIntPhysical(field, value)
		if err != nil {
			return err
		}
		if field.BitMask != nil {
			raw &= *field.BitMask
		}
		writeBitsInto(buf, field.ByteOffset, raw, field.BitLength, field.BitPosition, field.ByteOrder, field.BitMask)
		return nil

	default:
		return fmt.Errorf("unsupported encoding %q", field.Encoding)
	}
}

func writeBitsInto(buf []byte, byteOffset uint32, raw uint64, bitLength uint32, bitPos uint8, order binary.ByteOrder, bitMask *uint64) {
	coded := packBitsToBytes(raw, bitLength, bitPos, order, true)
	mask := bitUsageMask(bitLength, bitPos, order, true)
	if bitMask != nil {
		mask = packBitsToBytes(*bitMask, bitLength, bitPos, order, true)
	}
	for i := range coded {
		idx := int(byteOffset) + i
		buf[idx] = (buf[idx] &^ mask[i]) | (coded[i] & mask[i])
	}
}

func encodeBytesOrString(field Field, value any) ([]byte, error) {
	switch field.Encoding {
	case EncodingByteField:
		b, ok := value.([]byte)
		if !ok {
			return nil, fmt.Errorf("bytefield value has type %T, want []byte", value)
		}
		return b, nil
	case EncodingASCII:
		s, ok := scalar.StringValue(value)
		if !ok {
			return nil, fmt.Errorf("ASCII value has type %T, want string", value)
		}
		b := []byte(s)
		for _, c := range b {
			if c > 0x7f {
				return nil, fmt.Errorf("ASCII value contains non-ASCII byte %#02x", c)
			}
		}
		return b, nil
	case EncodingUTF8:
		s, ok := scalar.StringValue(value)
		if !ok {
			return nil, fmt.Errorf("UTF-8 value has type %T, want string", value)
		}
		if !utf8.ValidString(s) {
			return nil, fmt.Errorf("string is not valid UTF-8")
		}
		return []byte(s), nil
	case EncodingUnicode2:
		s, ok := scalar.StringValue(value)
		if !ok {
			return nil, fmt.Errorf("UTF-16 value has type %T, want string", value)
		}
		units := utf16.Encode([]rune(s))
		out := make([]byte, len(units)*2)
		for i, u := range units {
			field.ByteOrder.PutUint16(out[i*2:], u)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unexpected encoding %q", field.Encoding)
	}
}

func encodeFloatPhysical(field Field, value any) (float64, error) {
	bits := 64
	if field.Encoding == EncodingFloat {
		bits = 32
	}
	f, err := scalar.NumericFloat(value, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("float value must be finite")
	}
	if conv := field.Conversion; conv != nil {
		var raw float64
		if conv.Scale == 0 {
			if conv.InverseRaw == nil {
				return 0, fmt.Errorf("zero-factor linear conversion has no inverse")
			}
			raw = *conv.InverseRaw
		} else {
			raw = (f - conv.Offset) / conv.Scale
		}
		if err := checkInterval(raw, conv.LowerLimit, conv.UpperLimit); err != nil {
			return 0, err
		}
		f = raw
	}
	if bits == 32 {
		f = float64(float32(f))
		if math.IsInf(f, 0) {
			return 0, fmt.Errorf("value overflows float32")
		}
	}
	return f, nil
}

func encodeIntPhysical(field Field, value any) (uint64, error) {
	signed := field.Encoding == EncodingSigned

	// TEXTTABLE
	if len(field.Choices) > 0 {
		if label, ok := scalar.StringValue(value); ok {
			return encodeTextTableLabel(field, label)
		}
		// Allow raw integer fallback only if not strictly a label? For parity
		// with cdd, also allow exact integer values matching a choice or raw.
	}

	// SCALE-LINEAR
	if len(field.ScaleSegments) > 0 {
		return encodeScaleLinear(field, value)
	}

	// LINEAR
	if conv := field.Conversion; conv != nil {
		if conv.Scale == 0 {
			if conv.InverseRaw == nil {
				return 0, fmt.Errorf("zero-factor linear conversion has no inverse")
			}
			rawF := math.Round(*conv.InverseRaw)
			if err := checkInterval(rawF, conv.LowerLimit, conv.UpperLimit); err != nil {
				return 0, err
			}
			return encodeRoundedInt(field.BitLength, signed, rawF)
		}
		phys, err := scalar.LinearFloat(value)
		if err != nil {
			return 0, err
		}
		if conv.PhysType == EncodingUnsigned && phys < 0 {
			return 0, fmt.Errorf("negative physical value %v for unsigned physical type", phys)
		}
		raw, err := scalar.LinearRaw(field.BitLength, signed, phys, conv.Scale, conv.Offset)
		if err != nil {
			return 0, err
		}
		rawF := rawToFloat(field.BitLength, signed, raw)
		if err := checkInterval(rawF, conv.LowerLimit, conv.UpperLimit); err != nil {
			return 0, err
		}
		return raw, nil
	}

	// IDENTICAL
	if signed {
		i, err := scalar.ExactSigned(value)
		if err != nil {
			return 0, err
		}
		return scalar.EncodeSigned(field.BitLength, i)
	}
	u, err := scalar.ExactUnsigned(value)
	if err != nil {
		return 0, err
	}
	return scalar.EncodeUnsigned(field.BitLength, u)
}

func encodeTextTableLabel(field Field, label string) (uint64, error) {
	signed := field.Encoding == EncodingSigned
	found := false
	var chosen int64
	for _, c := range field.Choices {
		if c.Label != label {
			continue
		}
		var rawVal int64
		switch {
		case c.InverseRaw != nil:
			rawVal = *c.InverseRaw
		case c.HasLower:
			rawVal = c.Value
		case c.HasUpper:
			rawVal = c.UpperValue
		default:
			return 0, fmt.Errorf("label %q has no finite bound or inverse value", label)
		}
		if found && rawVal != chosen {
			return 0, fmt.Errorf("label %q is ambiguous", label)
		}
		found = true
		chosen = rawVal
	}
	if !found {
		if field.DefaultRaw != nil {
			return encodeInt64ToBits(field.BitLength, signed, *field.DefaultRaw)
		}
		return 0, fmt.Errorf("unknown label %q", label)
	}
	return encodeInt64ToBits(field.BitLength, signed, chosen)
}

func encodeScaleLinear(field Field, value any) (uint64, error) {
	signed := field.Encoding == EncodingSigned
	if label, ok := scalar.StringValue(value); ok {
		found := false
		var chosen int64
		for _, seg := range field.ScaleSegments {
			if seg.Label == nil || *seg.Label != label {
				continue
			}
			var rawVal int64
			switch {
			case seg.InverseRaw != nil:
				rawVal = *seg.InverseRaw
			case seg.LowerLimit != nil:
				rawVal = int64(math.Round(seg.LowerLimit.Value))
			case seg.UpperLimit != nil:
				rawVal = int64(math.Round(seg.UpperLimit.Value))
			default:
				return 0, fmt.Errorf("scale segment %q has no inverse or limit", label)
			}
			if found && rawVal != chosen {
				return 0, fmt.Errorf("label %q is ambiguous", label)
			}
			found = true
			chosen = rawVal
		}
		if !found {
			if field.DefaultRaw != nil {
				return encodeInt64ToBits(field.BitLength, signed, *field.DefaultRaw)
			}
			return 0, fmt.Errorf("unknown label %q", label)
		}
		return encodeInt64ToBits(field.BitLength, signed, chosen)
	}

	phys, err := scalar.LinearFloat(value)
	if err != nil {
		return 0, err
	}
	for _, seg := range field.ScaleSegments {
		if seg.Linear == nil {
			continue
		}
		conv := seg.Linear
		if conv.Scale == 0 {
			continue
		}
		if conv.PhysType == EncodingUnsigned && phys < 0 {
			continue
		}
		raw, err := scalar.LinearRaw(field.BitLength, signed, phys, conv.Scale, conv.Offset)
		if err != nil {
			continue
		}
		rawF := rawToFloat(field.BitLength, signed, raw)
		if checkInterval(rawF, seg.LowerLimit, seg.UpperLimit) == nil {
			return raw, nil
		}
	}
	return 0, fmt.Errorf("physical value %v matches no SCALE-LINEAR segment", value)
}

func encodeInt64ToBits(bits uint32, signed bool, v int64) (uint64, error) {
	if signed {
		return scalar.EncodeSigned(bits, v)
	}
	if v < 0 {
		return 0, fmt.Errorf("negative value %d for unsigned encoding", v)
	}
	return scalar.EncodeUnsigned(bits, uint64(v))
}

func encodeRoundedInt(bits uint32, signed bool, rounded float64) (uint64, error) {
	if math.Abs(rounded) > 1<<53 {
		return 0, fmt.Errorf("raw value %v cannot be represented exactly", rounded)
	}
	if signed {
		return scalar.EncodeSigned(bits, int64(rounded))
	}
	if rounded < 0 {
		return 0, fmt.Errorf("negative raw value %v for unsigned encoding", rounded)
	}
	return scalar.EncodeUnsigned(bits, uint64(rounded))
}

func decodeFieldFrom(payload []byte, field Field) (any, int, error) {
	if field.Encoding == EncodingStructArray {
		return decodeStructArrayFrom(payload, field)
	}
	if field.Variable != nil {
		return decodeVariableFieldFrom(payload, field)
	}
	byteLen := int((uint32(field.BitPosition) + field.BitLength + 7) / 8)
	start := int(field.ByteOffset)
	if len(payload) < start+byteLen {
		return nil, 0, fmt.Errorf("payload length %d is too short (need %d bytes)", len(payload), start+byteLen)
	}
	slice := payload[start : start+byteLen]
	val, err := decodeFixedSlice(slice, field)
	return val, start + byteLen, err
}

func decodeStructArrayFrom(payload []byte, field Field) (any, int, error) {
	start := int(field.ByteOffset)
	itemSize := int(field.ItemByteSize)
	if len(payload) < start {
		return nil, 0, fmt.Errorf("payload length %d is shorter than offset %d", len(payload), start)
	}
	var count int
	if field.Variable != nil {
		rem := len(payload) - start
		if rem%itemSize != 0 {
			return nil, 0, fmt.Errorf("remaining %d bytes is not a multiple of item size %d", rem, itemSize)
		}
		count = rem / itemSize
		if uint32(count) < field.Variable.Min {
			return nil, 0, fmt.Errorf("decoded %d items, want at least %d", count, field.Variable.Min)
		}
		if !field.Variable.Unbounded && uint32(count) > field.Variable.Max {
			return nil, 0, fmt.Errorf("decoded %d items, want at most %d", count, field.Variable.Max)
		}
	} else {
		count = int(field.ItemCount)
		if len(payload) < start+count*itemSize {
			return nil, 0, fmt.Errorf("payload length %d is too short for %d items of %d bytes", len(payload), count, itemSize)
		}
	}

	items := make([]Values, count)
	for i := range count {
		itemSlice := payload[start+i*itemSize : start+(i+1)*itemSize]
		vals := make(Values, len(field.Elements))
		for _, el := range field.Elements {
			v, _, err := decodeFieldFrom(itemSlice, el)
			if err != nil {
				return nil, 0, fmt.Errorf("item %d field %q: %w", i, el.Name, err)
			}
			vals[el.Name] = v
		}
		items[i] = vals
	}
	return items, start + count*itemSize, nil
}

func decodeVariableFieldFrom(payload []byte, field Field) (any, int, error) {
	start := int(field.ByteOffset)
	if len(payload) < start+int(field.Variable.Min) {
		return nil, 0, fmt.Errorf("payload ended before MIN-LENGTH %d", field.Variable.Min)
	}
	maxEnd := len(payload)
	if !field.Variable.Unbounded && start+int(field.Variable.Max) < maxEnd {
		maxEnd = start + int(field.Variable.Max)
	}

	term := terminationSeq(field)
	var dataEnd, nextPos int
	if field.Termination == TerminationEndOfPDU || len(term) == 0 {
		if !field.Variable.Unbounded && len(payload) > start+int(field.Variable.Max) {
			return nil, 0, fmt.Errorf("payload length %d exceeds MAX-LENGTH %d", len(payload)-start, field.Variable.Max)
		}
		dataEnd = len(payload)
		nextPos = len(payload)
	} else {
		// Scan for aligned terminator starting at start+Min.
		searchPos := start + int(field.Variable.Min)
		found := -1
		for searchPos+len(term) <= maxEnd {
			idx := bytes.Index(payload[searchPos:maxEnd], term)
			if idx < 0 {
				break
			}
			pos := searchPos + idx
			if (pos-start)%len(term) == 0 {
				found = pos
				break
			}
			searchPos = pos + 1
		}
		if found >= 0 {
			dataEnd = found
			nextPos = found + len(term)
		} else {
			dataEnd = maxEnd
			nextPos = maxEnd
		}
	}

	raw := payload[start:dataEnd]
	val, err := decodeBytesOrString(field, raw)
	return val, nextPos, err
}

func terminationSeq(field Field) []byte {
	switch field.Termination {
	case TerminationZero:
		if field.Encoding == EncodingUnicode2 {
			return []byte{0x00, 0x00}
		}
		return []byte{0x00}
	case TerminationHexFF:
		if field.Encoding == EncodingUnicode2 {
			return []byte{0xff, 0xff}
		}
		return []byte{0xff}
	default:
		return nil
	}
}

func decodeFixedSlice(slice []byte, field Field) (any, error) {
	switch field.Encoding {
	case EncodingASCII, EncodingUTF8, EncodingUnicode2, EncodingByteField:
		return decodeBytesOrString(field, slice)

	case EncodingFloat:
		bits := unpackBitsFromBytes(slice, 32, field.BitPosition, field.ByteOrder, true)
		f := float64(math.Float32frombits(uint32(bits)))
		if conv := field.Conversion; conv != nil {
			if err := checkInterval(f, conv.LowerLimit, conv.UpperLimit); err != nil {
				return nil, err
			}
			f = f*conv.Scale + conv.Offset
		}
		return f, nil

	case EncodingDouble:
		bits := unpackBitsFromBytes(slice, 64, field.BitPosition, field.ByteOrder, true)
		f := math.Float64frombits(bits)
		if conv := field.Conversion; conv != nil {
			if err := checkInterval(f, conv.LowerLimit, conv.UpperLimit); err != nil {
				return nil, err
			}
			f = f*conv.Scale + conv.Offset
		}
		return f, nil

	case EncodingUnsigned, EncodingSigned:
		raw := unpackBitsFromBytes(slice, field.BitLength, field.BitPosition, field.ByteOrder, true)
		if field.BitMask != nil {
			raw &= *field.BitMask
		}
		return decodeIntPhysical(field, raw)

	default:
		return nil, fmt.Errorf("unsupported encoding %q", field.Encoding)
	}
}

func decodeBytesOrString(field Field, raw []byte) (any, error) {
	switch field.Encoding {
	case EncodingByteField:
		out := make([]byte, len(raw))
		copy(out, raw)
		if field.BitMask != nil {
			applyByteFieldMask(out, *field.BitMask)
		}
		return out, nil
	case EncodingASCII:
		for _, c := range raw {
			if c > 0x7f {
				return nil, fmt.Errorf("ASCII data contains non-ASCII byte %#02x", c)
			}
		}
		return string(raw), nil
	case EncodingUTF8:
		if !utf8.Valid(raw) {
			return nil, fmt.Errorf("data is not valid UTF-8")
		}
		return string(raw), nil
	case EncodingUnicode2:
		if len(raw)%2 != 0 {
			return nil, fmt.Errorf("UTF-16 data has odd length %d", len(raw))
		}
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = field.ByteOrder.Uint16(raw[i*2:])
		}
		return string(utf16.Decode(units)), nil
	default:
		return nil, fmt.Errorf("unexpected encoding %q", field.Encoding)
	}
}

func decodeIntPhysical(field Field, raw uint64) (any, error) {
	signed := field.Encoding == EncodingSigned

	// TEXTTABLE
	if len(field.Choices) > 0 {
		if !signed && raw > math.MaxInt64 {
			// Value exceeds MaxInt64, so it satisfies every finite lower bound
			// and matches any choice with an infinite upper bound.
			for _, c := range field.Choices {
				if !c.HasUpper {
					return c.Label, nil
				}
			}
			if field.DefaultLabel != nil {
				return *field.DefaultLabel, nil
			}
			return nil, fmt.Errorf("raw value %d matches no TEXTTABLE entry", raw)
		}
		var signedVal int64
		if signed {
			signedVal = scalar.DecodeSigned(field.BitLength, raw)
		} else {
			signedVal = int64(raw)
		}
		for _, c := range field.Choices {
			if (!c.HasLower || signedVal >= c.Value) && (!c.HasUpper || signedVal <= c.UpperValue) {
				return c.Label, nil
			}
		}
		if field.DefaultLabel != nil {
			return *field.DefaultLabel, nil
		}
		return nil, fmt.Errorf("raw value %d matches no TEXTTABLE entry", signedVal)
	}

	// SCALE-LINEAR
	if len(field.ScaleSegments) > 0 {
		rawF := rawToFloat(field.BitLength, signed, raw)
		for _, seg := range field.ScaleSegments {
			if checkInterval(rawF, seg.LowerLimit, seg.UpperLimit) != nil {
				continue
			}
			if seg.Label != nil {
				return *seg.Label, nil
			}
			if seg.Linear != nil {
				return decodeLinearPhysical(rawF*seg.Linear.Scale+seg.Linear.Offset, seg.Linear.PhysType)
			}
		}
		if field.DefaultLabel != nil {
			return *field.DefaultLabel, nil
		}
		return nil, fmt.Errorf("raw value %v matches no SCALE-LINEAR segment", rawF)
	}

	// LINEAR
	if conv := field.Conversion; conv != nil {
		rawF := rawToFloat(field.BitLength, signed, raw)
		if err := checkInterval(rawF, conv.LowerLimit, conv.UpperLimit); err != nil {
			return nil, err
		}
		return decodeLinearPhysical(rawF*conv.Scale+conv.Offset, conv.PhysType)
	}

	// IDENTICAL
	if signed {
		return scalar.DecodeSigned(field.BitLength, raw), nil
	}
	return raw, nil
}

func decodeLinearPhysical(phys float64, physType Encoding) (any, error) {
	switch physType {
	case EncodingSigned:
		rounded := math.Round(phys)
		if math.IsNaN(rounded) || math.IsInf(rounded, 0) || rounded < -math.Exp2(63) || rounded >= math.Exp2(63) {
			return nil, fmt.Errorf("physical value %v overflows int64", phys)
		}
		return int64(rounded), nil
	case EncodingUnsigned:
		rounded := math.Round(phys)
		if math.IsNaN(rounded) || math.IsInf(rounded, 0) || rounded < 0 || rounded >= math.Exp2(64) {
			return nil, fmt.Errorf("physical value %v is outside uint64 range", phys)
		}
		return uint64(rounded), nil
	default:
		return phys, nil
	}
}

func rawToFloat(bits uint32, signed bool, raw uint64) float64 {
	if signed {
		return float64(scalar.DecodeSigned(bits, raw))
	}
	return float64(raw)
}

func checkInterval(v float64, low, high *IntervalBound) error {
	if low != nil {
		if low.Open {
			if !(v > low.Value) {
				return fmt.Errorf("value %v is not greater than lower limit %v", v, low.Value)
			}
		} else if v < low.Value {
			return fmt.Errorf("value %v is below lower limit %v", v, low.Value)
		}
	}
	if high != nil {
		if high.Open {
			if !(v < high.Value) {
				return fmt.Errorf("value %v is not less than upper limit %v", v, high.Value)
			}
		} else if v > high.Value {
			return fmt.Errorf("value %v exceeds upper limit %v", v, high.Value)
		}
	}
	return nil
}
