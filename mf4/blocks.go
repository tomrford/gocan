package mf4

import (
	"bytes"
	"compress/zlib"
	"crypto/md5" // MDF attachment checksum, not a security primitive.
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

const (
	commonBlockHeaderSize = 24
	maxBlockLinkCount     = 1 << 20
	maxMetaBlockCount     = 100_000

	hdTimeFlagLocal       = 1 << 0
	hdTimeFlagOffsetValid = 1 << 1
)

var (
	// ErrInvalidFormat indicates a malformed or truncated MDF 4 container.
	ErrInvalidFormat = errors.New("mf4: invalid MDF 4 file")
	// ErrUnfinalized indicates an UnFinMF file that was never finalized.
	ErrUnfinalized = errors.New("mf4: unfinalized MDF 4 file is not supported")
	// ErrUnsupportedVersion indicates an MDF version outside 4.x.
	ErrUnsupportedVersion = errors.New("mf4: unsupported MDF version")
	// ErrLimitExceeded indicates that an MDF 4 input exceeded a configured ReadOptions limit.
	ErrLimitExceeded = errors.New("mf4: input limit exceeded")
)

type blockHeader struct {
	id         [4]byte
	offset     uint64
	length     uint64
	linkCount  uint64
	dataOffset uint64
	dataLength uint64
}

type cachedText struct {
	text string
	kind [4]byte
}

type blockReader struct {
	r          io.ReaderAt
	size       int64
	budget     int64
	used       int64
	metaBlocks int

	textCache map[uint64]cachedText
	siCache   map[uint64]mdfSourceInfo
	ccCache   map[uint64]mdfConversion
}

func (b *blockReader) readAt(dst []byte, offset uint64) error {
	if offset > uint64(b.size) || uint64(len(dst)) > uint64(b.size)-offset {
		return fmt.Errorf("%w: truncated read at offset %d (%d bytes)", ErrInvalidFormat, offset, len(dst))
	}
	n, err := b.r.ReadAt(dst, int64(offset))
	if err != nil && (!errors.Is(err, io.EOF) || n != len(dst)) {
		return err
	}
	if n != len(dst) {
		return fmt.Errorf("%w: short read at offset %d", ErrInvalidFormat, offset)
	}
	return nil
}

func (b *blockReader) chargeBudget(n uint64) error {
	if n > uint64(math.MaxInt) || n > uint64(b.budget-b.used) {
		return fmt.Errorf("%w: materialized bytes exceed %d", ErrLimitExceeded, b.budget)
	}
	b.used += int64(n)
	return nil
}

func (b *blockReader) countMetaBlock() error {
	if b.metaBlocks >= maxMetaBlockCount {
		return fmt.Errorf("%w: metadata block count exceeds %d", ErrLimitExceeded, maxMetaBlockCount)
	}
	b.metaBlocks++
	return nil
}

func (b *blockReader) readHeader(offset uint64) (blockHeader, error) {
	var raw [commonBlockHeaderSize]byte
	if err := b.readAt(raw[:], offset); err != nil {
		return blockHeader{}, err
	}
	length := binary.LittleEndian.Uint64(raw[8:16])
	linkCount := binary.LittleEndian.Uint64(raw[16:24])
	if length < commonBlockHeaderSize || linkCount > maxBlockLinkCount {
		return blockHeader{}, fmt.Errorf("%w: invalid block header at offset %d", ErrInvalidFormat, offset)
	}
	linkBytes := linkCount * 8
	if length-commonBlockHeaderSize < linkBytes {
		return blockHeader{}, fmt.Errorf("%w: block links exceed length at offset %d", ErrInvalidFormat, offset)
	}
	if offset > uint64(b.size) || length > uint64(b.size)-offset {
		return blockHeader{}, fmt.Errorf("%w: block at offset %d extends past end of file", ErrInvalidFormat, offset)
	}
	return blockHeader{
		id:         [4]byte(raw[0:4]),
		offset:     offset,
		length:     length,
		linkCount:  linkCount,
		dataOffset: offset + commonBlockHeaderSize + linkBytes,
		dataLength: length - commonBlockHeaderSize - linkBytes,
	}, nil
}

func (b *blockReader) readLinks(hdr blockHeader) ([]uint64, error) {
	if hdr.linkCount == 0 {
		return nil, nil
	}
	byteLen := hdr.linkCount * 8
	if err := b.chargeBudget(byteLen); err != nil {
		return nil, err
	}
	buf := make([]byte, int(byteLen))
	if err := b.readAt(buf, hdr.offset+commonBlockHeaderSize); err != nil {
		return nil, err
	}
	links := make([]uint64, int(hdr.linkCount))
	for i := range links {
		links[i] = binary.LittleEndian.Uint64(buf[i*8:])
	}
	return links, nil
}

func (b *blockReader) readMetaData(hdr blockHeader) ([]byte, error) {
	if err := b.chargeBudget(hdr.dataLength); err != nil {
		return nil, err
	}
	buf := make([]byte, int(hdr.dataLength))
	if err := b.readAt(buf, hdr.dataOffset); err != nil {
		return nil, err
	}
	return buf, nil
}

func (b *blockReader) readText(offset uint64) (string, [4]byte, error) {
	if offset == 0 {
		return "", [4]byte{}, nil
	}
	if cached, ok := b.textCache[offset]; ok {
		return cached.text, cached.kind, nil
	}
	if err := b.countMetaBlock(); err != nil {
		return "", [4]byte{}, err
	}
	hdr, err := b.readHeader(offset)
	if err != nil {
		return "", [4]byte{}, err
	}
	if string(hdr.id[:]) != "##TX" && string(hdr.id[:]) != "##MD" {
		res := cachedText{kind: hdr.id}
		b.textCache[offset] = res
		return "", hdr.id, nil
	}
	data, err := b.readMetaData(hdr)
	if err != nil {
		return "", hdr.id, err
	}
	if idx := bytes.IndexByte(data, 0); idx >= 0 {
		data = data[:idx]
	}
	res := cachedText{text: string(data), kind: hdr.id}
	b.textCache[offset] = res
	return res.text, res.kind, nil
}

// collectData materializes a DT/DV/SD/DZ/DL/HL chain into a single byte slice,
// charging the shared reader budget.
func (b *blockReader) collectData(offset uint64) ([]byte, error) {
	if offset == 0 {
		return nil, nil
	}
	var out []byte
	seen := make(map[uint64]struct{})
	if err := b.collectDataAt(offset, false, seen, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *blockReader) collectDataAt(offset uint64, leaf bool, seen map[uint64]struct{}, out *[]byte) error {
	for offset != 0 {
		if _, dup := seen[offset]; dup {
			return fmt.Errorf("%w: cycle in data block links at offset %d", ErrInvalidFormat, offset)
		}
		seen[offset] = struct{}{}

		hdr, err := b.readHeader(offset)
		if err != nil {
			return err
		}
		if id := string(hdr.id[:]); leaf && (id == "##DL" || id == "##HL") {
			return fmt.Errorf("%w: nested data list at offset %d", ErrInvalidFormat, offset)
		}
		switch string(hdr.id[:]) {
		case "##DT", "##DV", "##SD":
			if err := b.chargeBudget(hdr.dataLength); err != nil {
				return err
			}
			n := int(hdr.dataLength)
			start := len(*out)
			*out = append(*out, make([]byte, n)...)
			if err := b.readAt((*out)[start:], hdr.dataOffset); err != nil {
				return err
			}
			return nil

		case "##DZ":
			if hdr.dataLength < 24 {
				return fmt.Errorf("%w: truncated DZ block at offset %d", ErrInvalidFormat, offset)
			}
			var dzHdr [24]byte
			if err := b.readAt(dzHdr[:], hdr.dataOffset); err != nil {
				return err
			}
			zipType := dzHdr[2]
			zipParam := binary.LittleEndian.Uint32(dzHdr[4:8])
			origSize := binary.LittleEndian.Uint64(dzHdr[8:16])
			compSize := binary.LittleEndian.Uint64(dzHdr[16:24])
			if compSize > hdr.dataLength-24 {
				return fmt.Errorf("%w: DZ compressed size exceeds block at offset %d", ErrInvalidFormat, offset)
			}
			if compSize > uint64(math.MaxInt) {
				return fmt.Errorf("%w: DZ compressed size exceeds limit", ErrLimitExceeded)
			}
			if err := b.chargeBudget(origSize); err != nil {
				return err
			}
			// Guard against huge compressed payloads even if origSize is small.
			if compSize > uint64(b.budget) {
				return fmt.Errorf("%w: DZ compressed payload exceeds %d bytes", ErrLimitExceeded, b.budget)
			}
			comp := make([]byte, int(compSize))
			if err := b.readAt(comp, hdr.dataOffset+24); err != nil {
				return err
			}
			inflated, err := inflateZlibExact(comp, int(origSize))
			if err != nil {
				return err
			}
			switch zipType {
			case 0:
				*out = append(*out, inflated...)
			case 1:
				if zipParam == 0 {
					return fmt.Errorf("%w: invalid DZ transposition column width %d", ErrInvalidFormat, zipParam)
				}
				if uint64(zipParam) <= uint64(len(inflated)) {
					untransposed, err := untranspose(inflated, int(zipParam))
					if err != nil {
						return err
					}
					*out = append(*out, untransposed...)
				} else {
					*out = append(*out, inflated...)
				}
			default:
				return fmt.Errorf("%w: unsupported DZ compression method %d", ErrInvalidFormat, zipType)
			}
			return nil

		case "##DL":
			if err := b.countMetaBlock(); err != nil {
				return err
			}
			links, err := b.readLinks(hdr)
			if err != nil {
				return err
			}
			if len(links) == 0 {
				return nil
			}
			for i := 1; i < len(links); i++ {
				if links[i] != 0 {
					if err := b.collectDataAt(links[i], true, seen, out); err != nil {
						return err
					}
				}
			}
			offset = links[0]

		case "##HL":
			if err := b.countMetaBlock(); err != nil {
				return err
			}
			links, err := b.readLinks(hdr)
			if err != nil {
				return err
			}
			var next uint64
			for _, l := range links {
				if l != 0 {
					next = l
					break
				}
			}
			if next == 0 {
				return nil
			}
			offset = next

		default:
			return fmt.Errorf("%w: unsupported data block %q at offset %d", ErrInvalidFormat, string(hdr.id[:]), offset)
		}
	}
	return nil
}

func inflateZlibExact(compressed []byte, expected int) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("%w: zlib header: %v", ErrInvalidFormat, err)
	}
	defer zr.Close()

	limited := io.LimitReader(zr, int64(expected)+1)
	buf := bytes.NewBuffer(make([]byte, 0, expected))
	if _, err := io.Copy(buf, limited); err != nil {
		return nil, fmt.Errorf("%w: zlib inflate: %v", ErrInvalidFormat, err)
	}
	if buf.Len() != expected {
		return nil, fmt.Errorf("%w: zlib inflated size %d does not match expected %d", ErrInvalidFormat, buf.Len(), expected)
	}
	return buf.Bytes(), nil
}

func untranspose(data []byte, rowSize int) ([]byte, error) {
	if rowSize <= 0 {
		return nil, fmt.Errorf("%w: invalid DZ transposition column width %d", ErrInvalidFormat, rowSize)
	}
	rowCount := len(data) / rowSize
	if rowCount == 0 {
		return data, nil
	}
	matrixSize := rowCount * rowSize
	out := make([]byte, len(data))
	for col := range rowSize {
		base := col * rowCount
		for row := range rowCount {
			out[row*rowSize+col] = data[base+row]
		}
	}
	copy(out[matrixSize:], data[matrixSize:])
	return out, nil
}

// MDF 4 container index structures (kept general enough to support future
// decoded-channel readers without changing block parsing).

type mdfSourceInfo struct {
	name    string
	path    string
	siType  uint8
	busType uint8
}

func (si mdfSourceInfo) isCAN() bool {
	return si.siType == 2 && si.busType == 2
}

type mdfConversion struct {
	problem string
	kind    uint8
	values  []float64
}

func (c mdfConversion) apply(raw float64) (float64, bool) {
	switch c.kind {
	case 0:
		return raw, true
	case 1:
		if len(c.values) >= 2 {
			return c.values[0] + c.values[1]*raw, true
		}
		return raw, true
	case 2:
		v := c.values
		num := v[0]*raw*raw + v[1]*raw + v[2]
		den := v[3]*raw*raw + v[4]*raw + v[5]
		if math.Abs(den) <= 1e-15 {
			return 0, false
		}
		return num / den, true
	case 4, 5:
		if math.IsNaN(raw) || math.IsInf(raw, 0) {
			return 0, false
		}
		// Pairs are sorted by raw value. Clamp outside the table.
		v := c.values
		i := 2 * sort.Search(len(v)/2, func(i int) bool { return v[2*i] >= raw })
		if i == len(v) {
			return v[i-1], true
		}
		if i == 0 || v[i] == raw {
			return v[i+1], true
		}
		lo, hi := v[i-2], v[i]
		if c.kind == 4 {
			return v[i-1] + (raw-lo)/(hi-lo)*(v[i+1]-v[i-1]), true
		}
		// Nearest neighbour, choosing the lower key on a tie.
		if raw-lo <= hi-raw {
			return v[i-1], true
		}
		return v[i+1], true
	default:
		return 0, false
	}
}

type mdfChannel struct {
	address         uint64
	name            string
	channelType     uint8
	syncType        uint8
	dataType        uint8
	bitOffset       uint8
	byteOffset      uint32
	bitCount        uint32
	flags           uint32
	invalidationBit uint32
	dataAddr        uint64
	source          mdfSourceInfo
	conversion      mdfConversion
	attachments     []uint64
}

type mdfChannelGroup struct {
	address          uint64
	name             string
	recordID         uint64
	cycles           uint64
	flags            uint16
	pathSep          byte
	sampleSize       uint32
	invalidationSize uint32
	source           mdfSourceInfo
	channels         []mdfChannel
}

type mdfDataGroup struct {
	address      uint64
	dataAddr     uint64
	recordIDSize uint8
	groups       []mdfChannelGroup
}

type mdfAttachment struct {
	address uint64
	name    string
	data    []byte
}

type mdfEvent struct {
	evType        uint8
	syncType      uint8
	syncBaseValue int64
	syncFactor    float64
	name          string
	comment       string
}

type mdfIndex struct {
	startTimeNs  uint64
	tzOffsetMin  int16
	dstOffsetMin int16
	timeFlags    uint8
	comment      string
	properties   map[string]string
	toolName     string
	toolVersion  string
	dataGroups   []mdfDataGroup
	attachments  []mdfAttachment
	events       []mdfEvent
}

func (b *blockReader) parseIndex(maxAttachmentBytes int64, addDiag func(offset int64, format string, args ...any)) (*mdfIndex, error) {
	if b.size < 64+commonBlockHeaderSize {
		return nil, fmt.Errorf("%w: file too short (%d bytes)", ErrInvalidFormat, b.size)
	}
	var idBlock [64]byte
	if err := b.readAt(idBlock[:], 0); err != nil {
		return nil, err
	}
	sig := string(idBlock[0:8])
	if sig == "UnFinMF " {
		return nil, ErrUnfinalized
	}
	if sig != "MDF     " {
		return nil, fmt.Errorf("%w: unexpected signature %q", ErrInvalidFormat, sig)
	}
	ver := strings.TrimRight(string(idBlock[8:16]), " \x00")
	if !strings.HasPrefix(ver, "4") {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedVersion, ver)
	}

	if err := b.countMetaBlock(); err != nil {
		return nil, err
	}
	hdHdr, err := b.readHeader(64)
	if err != nil {
		return nil, err
	}
	if string(hdHdr.id[:]) != "##HD" || hdHdr.linkCount < 6 || hdHdr.dataLength < 8 {
		return nil, fmt.Errorf("%w: invalid HD block", ErrInvalidFormat)
	}
	hdLinks, err := b.readLinks(hdHdr)
	if err != nil {
		return nil, err
	}
	hdData, err := b.readMetaData(hdHdr)
	if err != nil {
		return nil, err
	}

	idx := &mdfIndex{
		startTimeNs: binary.LittleEndian.Uint64(hdData[0:8]),
	}
	if len(hdData) >= 13 {
		idx.tzOffsetMin = int16(binary.LittleEndian.Uint16(hdData[8:10]))
		idx.dstOffsetMin = int16(binary.LittleEndian.Uint16(hdData[10:12]))
		idx.timeFlags = hdData[12]
	}

	// Header comment / properties (HD link 5).
	if hdLinks[5] != 0 {
		text, kind, err := b.readText(hdLinks[5])
		if err != nil {
			if errors.Is(err, ErrLimitExceeded) {
				return nil, err
			}
			addDiag(int64(hdLinks[5]), "could not read header metadata: %v", err)
		} else if string(kind[:]) == "##MD" {
			idx.comment, idx.properties = parseHDComment(text)
		} else {
			idx.comment = text
		}
	}

	// First file history block (HD link 1) for tool name/version.
	if hdLinks[1] != 0 {
		if fhHdr, err := b.readHeader(hdLinks[1]); err == nil && string(fhHdr.id[:]) == "##FH" && fhHdr.linkCount >= 2 {
			if fhLinks, err := b.readLinks(fhHdr); err == nil && fhLinks[1] != 0 {
				if text, kind, err := b.readText(fhLinks[1]); err == nil && string(kind[:]) == "##MD" {
					idx.toolName, idx.toolVersion = parseFHComment(text)
				} else if errors.Is(err, ErrLimitExceeded) {
					return nil, err
				}
			} else if errors.Is(err, ErrLimitExceeded) {
				return nil, err
			}
		}
	}

	idx.dataGroups, err = b.parseDataGroups(hdLinks[0])
	if err != nil {
		return nil, err
	}

	idx.attachments, err = b.parseAttachments(hdLinks[3], maxAttachmentBytes, addDiag)
	if err != nil {
		return nil, err
	}

	idx.events, err = b.parseEvents(hdLinks[4], addDiag)
	if err != nil {
		return nil, err
	}

	return idx, nil
}

func (b *blockReader) parseDataGroups(first uint64) ([]mdfDataGroup, error) {
	var groups []mdfDataGroup
	seen := make(map[uint64]struct{})
	for addr := first; addr != 0; {
		if _, dup := seen[addr]; dup {
			return nil, fmt.Errorf("%w: cycle in DG chain at offset %d", ErrInvalidFormat, addr)
		}
		seen[addr] = struct{}{}
		if err := b.countMetaBlock(); err != nil {
			return nil, err
		}

		hdr, err := b.readHeader(addr)
		if err != nil {
			return nil, err
		}
		if string(hdr.id[:]) != "##DG" || hdr.linkCount < 4 || hdr.dataLength < 1 {
			return nil, fmt.Errorf("%w: invalid DG block at offset %d", ErrInvalidFormat, addr)
		}
		links, err := b.readLinks(hdr)
		if err != nil {
			return nil, err
		}
		data, err := b.readMetaData(hdr)
		if err != nil {
			return nil, err
		}

		cgs, err := b.parseChannelGroups(links[1])
		if err != nil {
			return nil, err
		}
		groups = append(groups, mdfDataGroup{
			address:      addr,
			dataAddr:     links[2],
			recordIDSize: data[0],
			groups:       cgs,
		})
		addr = links[0]
	}
	return groups, nil
}

func (b *blockReader) parseChannelGroups(first uint64) ([]mdfChannelGroup, error) {
	var groups []mdfChannelGroup
	seen := make(map[uint64]struct{})
	for addr := first; addr != 0; {
		if _, dup := seen[addr]; dup {
			return nil, fmt.Errorf("%w: cycle in CG chain at offset %d", ErrInvalidFormat, addr)
		}
		seen[addr] = struct{}{}
		if err := b.countMetaBlock(); err != nil {
			return nil, err
		}

		hdr, err := b.readHeader(addr)
		if err != nil {
			return nil, err
		}
		if string(hdr.id[:]) != "##CG" || hdr.linkCount < 6 || hdr.dataLength < 32 {
			return nil, fmt.Errorf("%w: invalid CG block at offset %d", ErrInvalidFormat, addr)
		}
		links, err := b.readLinks(hdr)
		if err != nil {
			return nil, err
		}
		data, err := b.readMetaData(hdr)
		if err != nil {
			return nil, err
		}
		name, _, err := b.readText(links[2])
		if err != nil {
			return nil, err
		}
		si, err := b.parseSourceInfo(links[3])
		if err != nil {
			return nil, err
		}
		var channels []mdfChannel
		cnSeen := make(map[uint64]struct{})
		if err := b.parseChannelChain(links[1], cnSeen, &channels); err != nil {
			return nil, err
		}
		pathSep := byte('.')
		if sep := binary.LittleEndian.Uint16(data[18:20]); sep != 0 && sep < 128 {
			pathSep = byte(sep)
		}
		groups = append(groups, mdfChannelGroup{
			address:          addr,
			name:             name,
			recordID:         binary.LittleEndian.Uint64(data[0:8]),
			cycles:           binary.LittleEndian.Uint64(data[8:16]),
			flags:            binary.LittleEndian.Uint16(data[16:18]),
			pathSep:          pathSep,
			sampleSize:       binary.LittleEndian.Uint32(data[24:28]),
			invalidationSize: binary.LittleEndian.Uint32(data[28:32]),
			source:           si,
			channels:         channels,
		})
		addr = links[0]
	}
	return groups, nil
}

func (b *blockReader) parseChannelChain(first uint64, seen map[uint64]struct{}, out *[]mdfChannel) error {
	for addr := first; addr != 0; {
		if _, dup := seen[addr]; dup {
			return fmt.Errorf("%w: cycle in CN chain at offset %d", ErrInvalidFormat, addr)
		}
		seen[addr] = struct{}{}
		if err := b.countMetaBlock(); err != nil {
			return err
		}

		hdr, err := b.readHeader(addr)
		if err != nil {
			return err
		}
		if string(hdr.id[:]) != "##CN" || hdr.linkCount < 8 || hdr.dataLength < 24 {
			return fmt.Errorf("%w: invalid CN block at offset %d", ErrInvalidFormat, addr)
		}
		links, err := b.readLinks(hdr)
		if err != nil {
			return err
		}
		data, err := b.readMetaData(hdr)
		if err != nil {
			return err
		}
		name, _, err := b.readText(links[2])
		if err != nil {
			return err
		}
		si, err := b.parseSourceInfo(links[3])
		if err != nil {
			return err
		}
		var conv mdfConversion
		if (data[0] == 2 || data[0] == 3) && data[1] == 1 {
			conv, err = b.parseConversion(links[4])
			if err != nil {
				return err
			}
		}
		var attachments []uint64
		attCount := int(binary.LittleEndian.Uint16(data[22:24]))
		if attCount > 0 && 8+attCount <= len(links) {
			attachments = make([]uint64, 0, attCount)
			for i := range attCount {
				if links[8+i] != 0 {
					attachments = append(attachments, links[8+i])
				}
			}
		}

		*out = append(*out, mdfChannel{
			address:         addr,
			name:            name,
			channelType:     data[0],
			syncType:        data[1],
			dataType:        data[2],
			bitOffset:       data[3],
			byteOffset:      binary.LittleEndian.Uint32(data[4:8]),
			bitCount:        binary.LittleEndian.Uint32(data[8:12]),
			flags:           binary.LittleEndian.Uint32(data[12:16]),
			invalidationBit: binary.LittleEndian.Uint32(data[16:20]),
			dataAddr:        links[5],
			source:          si,
			conversion:      conv,
			attachments:     attachments,
		})

		if comp := links[1]; comp != 0 {
			compHdr, err := b.readHeader(comp)
			if err != nil {
				return err
			}
			if string(compHdr.id[:]) == "##CN" {
				if err := b.parseChannelChain(comp, seen, out); err != nil {
					return err
				}
			}
		}
		addr = links[0]
	}
	return nil
}

func (b *blockReader) parseSourceInfo(addr uint64) (mdfSourceInfo, error) {
	if addr == 0 {
		return mdfSourceInfo{}, nil
	}
	if cached, ok := b.siCache[addr]; ok {
		return cached, nil
	}
	if err := b.countMetaBlock(); err != nil {
		return mdfSourceInfo{}, err
	}
	hdr, err := b.readHeader(addr)
	if err != nil {
		return mdfSourceInfo{}, err
	}
	if string(hdr.id[:]) != "##SI" || hdr.linkCount < 3 || hdr.dataLength < 2 {
		b.siCache[addr] = mdfSourceInfo{}
		return mdfSourceInfo{}, nil
	}
	links, err := b.readLinks(hdr)
	if err != nil {
		return mdfSourceInfo{}, err
	}
	data, err := b.readMetaData(hdr)
	if err != nil {
		return mdfSourceInfo{}, err
	}
	name, _, err := b.readText(links[0])
	if err != nil {
		return mdfSourceInfo{}, err
	}
	pathText, _, err := b.readText(links[1])
	if err != nil {
		return mdfSourceInfo{}, err
	}
	si := mdfSourceInfo{
		name:    name,
		path:    pathText,
		siType:  data[0],
		busType: data[1],
	}
	b.siCache[addr] = si
	return si, nil
}

func (b *blockReader) parseConversion(addr uint64) (mdfConversion, error) {
	if addr == 0 {
		return mdfConversion{}, nil
	}
	if cached, ok := b.ccCache[addr]; ok {
		return cached, nil
	}
	if err := b.countMetaBlock(); err != nil {
		return mdfConversion{}, err
	}
	hdr, err := b.readHeader(addr)
	if err != nil {
		return mdfConversion{}, err
	}
	if string(hdr.id[:]) != "##CC" || hdr.linkCount < 4 || hdr.dataLength < 8 {
		return mdfConversion{}, fmt.Errorf("%w: invalid CC block at offset %d", ErrInvalidFormat, addr)
	}
	data, err := b.readMetaData(hdr)
	if err != nil {
		return mdfConversion{}, err
	}
	kind := data[0]
	var values []float64
	if kind == 1 || kind == 2 || kind == 4 || kind == 5 {
		valCount := int(binary.LittleEndian.Uint16(data[6:8]))
		const valOffset = 24 // after the header and physical range
		if valOffset+valCount*8 > len(data) {
			return mdfConversion{}, fmt.Errorf("%w: truncated CC values at offset %d", ErrInvalidFormat, addr)
		}
		values = make([]float64, valCount)
		for i := range valCount {
			values[i] = math.Float64frombits(binary.LittleEndian.Uint64(data[valOffset+i*8:]))
		}
	}
	conv := mdfConversion{
		kind:   kind,
		values: values,
	}
	// Validate once per shared CC block, before any group uses it.
	switch kind {
	case 0, 1:
	case 2:
		if len(values) != 6 {
			conv.problem = "invalid"
		}
	case 4, 5:
		if len(values) == 0 || len(values)%2 != 0 {
			conv.problem = "invalid"
			break
		}
		for i := 0; i < len(values); i += 2 {
			if math.IsNaN(values[i]) || math.IsInf(values[i], 0) || i > 0 && values[i] <= values[i-2] {
				conv.problem = "invalid"
				break
			}
		}
	default:
		conv.problem = "unsupported"
	}
	b.ccCache[addr] = conv
	return conv, nil
}

func (b *blockReader) parseAttachments(first uint64, maxAttachmentBytes int64, addDiag func(int64, string, ...any)) ([]mdfAttachment, error) {
	var attachments []mdfAttachment
	seen := make(map[uint64]struct{})
	var attUsed uint64
	attLimit := uint64(maxAttachmentBytes)

	for addr := first; addr != 0; {
		if _, dup := seen[addr]; dup {
			return nil, fmt.Errorf("%w: cycle in AT chain at offset %d", ErrInvalidFormat, addr)
		}
		seen[addr] = struct{}{}
		if err := b.countMetaBlock(); err != nil {
			return nil, err
		}

		hdr, err := b.readHeader(addr)
		if err != nil {
			return nil, err
		}
		if string(hdr.id[:]) != "##AT" || hdr.linkCount < 4 || hdr.dataLength < 40 {
			return nil, fmt.Errorf("%w: invalid AT block at offset %d", ErrInvalidFormat, addr)
		}
		links, err := b.readLinks(hdr)
		if err != nil {
			return nil, err
		}
		var atHdr [40]byte
		if err := b.readAt(atHdr[:], hdr.dataOffset); err != nil {
			return nil, err
		}
		name, _, err := b.readText(links[1])
		if err != nil {
			return nil, err
		}
		mime, _, err := b.readText(links[2])
		if err != nil {
			return nil, err
		}

		flags := binary.LittleEndian.Uint16(atHdr[0:2])
		origSize := binary.LittleEndian.Uint64(atHdr[24:32])
		embSize := binary.LittleEndian.Uint64(atHdr[32:40])

		isEmbedded := flags&attachmentEmbedded != 0
		isCompressed := flags&2 != 0
		hasMD5 := flags&attachmentMD5Valid != 0

		switch {
		case isARXMLAttachment(name, mime):
			addDiag(int64(addr), "ARXML attachment %q is not supported", displayAttachmentName(name, "ARXML"))
		case isDBCAttachment(name, mime):
			switch {
			case !isEmbedded:
				addDiag(int64(addr), "DBC attachment %q is external and cannot be read", displayAttachmentName(name, "DBC"))
			case origSize > attLimit || origSize > attLimit-attUsed || origSize > uint64(math.MaxInt):
				addDiag(int64(addr), "embedded DBC %q (%d bytes) exceeds %d byte attachment limit", displayAttachmentName(name, "DBC"), origSize, maxAttachmentBytes)
			case embSize > hdr.dataLength-40:
				addDiag(int64(addr), "embedded DBC %q payload is truncated", displayAttachmentName(name, "DBC"))
			case !isCompressed && embSize != origSize:
				addDiag(int64(addr), "embedded DBC %q size mismatch (%d != %d)", displayAttachmentName(name, "DBC"), embSize, origSize)
			case embSize > attLimit || embSize > uint64(math.MaxInt):
				addDiag(int64(addr), "embedded DBC %q compressed size %d exceeds %d byte attachment limit", displayAttachmentName(name, "DBC"), embSize, maxAttachmentBytes)
			default:
				raw := make([]byte, int(embSize))
				if err := b.readAt(raw, hdr.dataOffset+40); err != nil {
					return nil, err
				}
				var payload []byte
				if isCompressed {
					payload, err = inflateZlibExact(raw, int(origSize))
					if err != nil {
						addDiag(int64(addr), "embedded DBC %q decompression failed: %v", displayAttachmentName(name, "DBC"), err)
						payload = nil
					}
				} else {
					payload = raw
				}
				if payload != nil && hasMD5 {
					if md5.Sum(payload) != [16]byte(atHdr[8:24]) {
						addDiag(int64(addr), "embedded DBC %q MD5 checksum mismatch", displayAttachmentName(name, "DBC"))
						payload = nil
					}
				}
				if payload != nil {
					attUsed += origSize
					attachments = append(attachments, mdfAttachment{address: addr, name: name, data: payload})
				}
			}
		}

		addr = links[0]
	}
	return attachments, nil
}

func (b *blockReader) parseEvents(first uint64, addDiag func(int64, string, ...any)) ([]mdfEvent, error) {
	var events []mdfEvent
	seen := make(map[uint64]struct{})
	for addr := first; addr != 0; {
		if _, dup := seen[addr]; dup {
			return nil, fmt.Errorf("%w: cycle in EV chain at offset %d", ErrInvalidFormat, addr)
		}
		seen[addr] = struct{}{}
		if err := b.countMetaBlock(); err != nil {
			return nil, err
		}

		hdr, err := b.readHeader(addr)
		if err != nil {
			return nil, err
		}
		if string(hdr.id[:]) != "##EV" || hdr.linkCount < 5 || hdr.dataLength < 32 {
			addDiag(int64(addr), "skipped invalid EV block")
			return events, nil
		}
		links, err := b.readLinks(hdr)
		if err != nil {
			return nil, err
		}
		data, err := b.readMetaData(hdr)
		if err != nil {
			return nil, err
		}
		name, _, err := b.readText(links[3])
		if err != nil {
			return nil, err
		}
		comment, _, err := b.readText(links[4])
		if err != nil {
			return nil, err
		}
		events = append(events, mdfEvent{
			evType:        data[0],
			syncType:      data[1],
			syncBaseValue: int64(binary.LittleEndian.Uint64(data[16:24])),
			syncFactor:    math.Float64frombits(binary.LittleEndian.Uint64(data[24:32])),
			name:          name,
			comment:       comment,
		})
		addr = links[0]
	}
	return events, nil
}

func isDBCAttachment(name, mime string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".dbc") || strings.Contains(strings.ToLower(mime), "dbc")
}

func isARXMLAttachment(name, mime string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".arxml") || strings.Contains(strings.ToLower(mime), "arxml")
}

func displayAttachmentName(name, fallback string) string {
	if strings.TrimSpace(name) == "" {
		return fallback
	}
	return name
}

func parseHDComment(xmlText string) (string, map[string]string) {
	type prop struct {
		Name  string `xml:"name,attr"`
		Value string `xml:",chardata"`
	}
	var doc struct {
		Text       string `xml:"TX"`
		Properties []prop `xml:"common_properties>e"`
	}
	if err := xml.Unmarshal([]byte(xmlText), &doc); err != nil {
		return "", nil
	}
	var props map[string]string
	if len(doc.Properties) > 0 {
		props = make(map[string]string, len(doc.Properties))
		for _, p := range doc.Properties {
			if p.Name != "" {
				props[p.Name] = p.Value
			}
		}
	}
	return doc.Text, props
}

func parseFHComment(xmlText string) (toolName, toolVersion string) {
	var doc struct {
		ToolID      string `xml:"tool_id"`
		ToolVersion string `xml:"tool_version"`
	}
	if err := xml.Unmarshal([]byte(xmlText), &doc); err != nil {
		return "", ""
	}
	return doc.ToolID, doc.ToolVersion
}

func parseEVCommentTX(xmlText string) string {
	var doc struct {
		Text string `xml:"TX"`
	}
	if err := xml.Unmarshal([]byte(xmlText), &doc); err != nil {
		return xmlText
	}
	return doc.Text
}
