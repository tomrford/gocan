package odx

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tomrford/gocan/internal/xmldoc"
)

// Definition errors returned by Parse/ParsePDX/ParseFile/ParseFiles and
// recorded in Err fields or CodecError match ErrInvalid or ErrUnsupported with
// errors.Is. Reader/filesystem failures, selection errors, and runtime payload
// or value errors from Encode/Decode match neither.
var (
	// ErrInvalid means an ODX document or PDX archive is malformed or
	// inconsistent: invalid XML/ZIP, missing required elements, cyclic
	// inheritance, unresolved or ambiguous references, or invalid layouts.
	ErrInvalid = errors.New("odx: invalid document")
	// ErrUnsupported means an ODX document uses a construct outside the
	// supported UDS subset.
	ErrUnsupported = errors.New("odx: unsupported construct")
)

var odxXMLOptions = xmldoc.Options{
	RichTextRoot: "DESC",
	BlockTags:    []string{"p", "li", "div"},
	BreakTags:    []string{"br"},
}

type rawCategory struct {
	source       string
	modelVersion string
	tag          string
	shortName    string
	node         *xmldoc.Element
}

// Document is a parsed ODX XML document or PDX container. Select resolves one
// diagnostic layer (including its inherited parent chain) without re-reading
// the XML. Calls to Select may run concurrently and return independent
// Database snapshots.
type Document struct {
	ShortName    string
	ModelVersion string
	Layers       []LayerInfo
	Diagnostics  []Diagnostic

	source     string
	categories []rawCategory
	index      *docIndex
}

// Parse decodes one standalone ODX XML document from r.
func Parse(name string, r io.Reader) (*Document, error) {
	if r == nil {
		return nil, errors.New("odx: reader is nil")
	}
	if name == "" {
		name = "input"
	}
	cat, diag, err := parseODXReader(name, r)
	if err != nil {
		return nil, err
	}
	doc := &Document{
		source:       name,
		ShortName:    cat.shortName,
		ModelVersion: cat.modelVersion,
		categories:   []rawCategory{cat},
	}
	if diag != nil {
		doc.Diagnostics = append(doc.Diagnostics, *diag)
	}
	doc.finalize()
	return doc, nil
}

// ParsePDX decodes a PDX ZIP archive from r with byte length size.
func ParsePDX(name string, r io.ReaderAt, size int64) (*Document, error) {
	if r == nil {
		return nil, errors.New("odx: reader is nil")
	}
	if name == "" {
		name = "input.pdx"
	}
	rec := &recordingReaderAt{reader: r}
	zr, err := zip.NewReader(rec, size)
	if err != nil {
		if rec.err != nil {
			return nil, sourceError(name, fmt.Errorf("read PDX archive: %w", rec.err))
		}
		if errors.Is(err, zip.ErrAlgorithm) {
			return nil, sourceError(name, unsupportedf("open PDX archive: %w", err))
		}
		return nil, sourceError(name, invalidf("open PDX archive: %w", err))
	}

	doc := &Document{source: name}
	var odxEntries []*zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := strings.ToLower(path.Base(f.Name))
		ext := strings.ToLower(path.Ext(base))
		switch {
		case base == "index.xml":
			if sn, err := parsePDXIndex(name+"/"+f.Name, f); err != nil {
				doc.Diagnostics = append(doc.Diagnostics, Diagnostic{
					Path:    f.Name,
					Kind:    DiagnosticDocument,
					Message: err.Error(),
				})
			} else if sn != "" {
				doc.ShortName = sn
			}
		case strings.HasPrefix(ext, ".odx"):
			odxEntries = append(odxEntries, f)
		}
	}
	if len(odxEntries) == 0 {
		return nil, sourceError(name, invalidf("PDX archive contains no ODX documents"))
	}

	for _, f := range odxEntries {
		rc, err := f.Open()
		if err != nil {
			return nil, sourceError(name+"/"+f.Name, fmt.Errorf("open archive member: %w", err))
		}
		cat, diag, parseErr := parseODXReader(name+"/"+f.Name, rc)
		closeErr := rc.Close()
		if parseErr != nil {
			return nil, parseErr
		}
		if closeErr != nil {
			return nil, sourceError(name+"/"+f.Name, fmt.Errorf("close archive member: %w", closeErr))
		}
		doc.addCategory(cat, diag)
	}
	doc.finalize()
	return doc, nil
}

// ParseFile opens and parses either a PDX archive or a standalone ODX XML file.
func ParseFile(filePath string) (*Document, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	var magic [4]byte
	n, readErr := io.ReadFull(file, magic[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, readErr
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	isZip := n == 4 && bytes.Equal(magic[:], []byte{'P', 'K', 0x03, 0x04})
	if isZip || strings.EqualFold(filepath.Ext(filePath), ".pdx") {
		return ParsePDX(filePath, file, info.Size())
	}
	return Parse(filePath, file)
}

// ParseFiles loads multiple loose ODX XML files (and/or PDX archives) into one
// linked Document so cross-file DOCREF references resolve across all inputs.
func ParseFiles(paths ...string) (*Document, error) {
	if len(paths) == 0 {
		return nil, errors.New("odx: no input files supplied")
	}
	if len(paths) == 1 {
		return ParseFile(paths[0])
	}
	combined := &Document{source: paths[0]}
	for _, p := range paths {
		sub, err := ParseFile(p)
		if err != nil {
			return nil, err
		}
		if combined.ShortName == "" {
			combined.ShortName = sub.ShortName
		}
		combined.Diagnostics = append(combined.Diagnostics, sub.Diagnostics...)
		for _, cat := range sub.categories {
			combined.addCategory(cat, nil)
		}
	}
	combined.finalize()
	return combined, nil
}

func (doc *Document) addCategory(cat rawCategory, diag *Diagnostic) {
	if doc.ModelVersion == "" {
		doc.ModelVersion = cat.modelVersion
	} else if cat.modelVersion != "" && doc.ModelVersion != cat.modelVersion {
		doc.Diagnostics = append(doc.Diagnostics, Diagnostic{
			Path:    cat.source,
			Source:  Metadata{ShortName: cat.shortName},
			Kind:    DiagnosticDocument,
			Message: fmt.Sprintf("mixed ODX model versions %q and %q", doc.ModelVersion, cat.modelVersion),
		})
	}
	if doc.ShortName == "" {
		doc.ShortName = cat.shortName
	}
	if diag != nil {
		doc.Diagnostics = append(doc.Diagnostics, *diag)
	}
	doc.categories = append(doc.categories, cat)
}

func (doc *Document) finalize() {
	doc.index = buildDocIndex(doc)
	for _, layer := range doc.index.layers {
		if layer.info.Kind == LayerECUSharedData {
			continue
		}
		doc.Layers = append(doc.Layers, layer.info)
	}
}

// Select resolves the diagnostic layer named shortName (including its
// inherited parent layers and effective communication parameters).
//
// Passing "" selects automatically only when there is exactly one ECU-VARIANT,
// or—if no ECU-VARIANT is declared—exactly one BASE-VARIANT.
func (doc *Document) Select(shortName string) (*Database, error) {
	if doc == nil || doc.index == nil {
		return nil, errors.New("odx: document has not been parsed")
	}
	target, err := doc.findSelectableLayer(shortName)
	if err != nil {
		return nil, sourceError(doc.source, err)
	}
	return resolveDatabase(doc, target), nil
}

func (doc *Document) findSelectableLayer(shortName string) (*rawLayer, error) {
	if shortName == "" {
		var ecuVariants, baseVariants []*rawLayer
		for _, layer := range doc.index.layers {
			switch layer.info.Kind {
			case LayerECUVariant:
				ecuVariants = append(ecuVariants, layer)
			case LayerBaseVariant:
				baseVariants = append(baseVariants, layer)
			}
		}
		if len(ecuVariants) == 1 {
			return ecuVariants[0], nil
		}
		if len(ecuVariants) > 1 {
			return nil, fmt.Errorf("%d ECU-VARIANT layers declared; select one explicitly", len(ecuVariants))
		}
		if len(baseVariants) == 1 {
			return baseVariants[0], nil
		}
		if len(baseVariants) > 1 {
			return nil, fmt.Errorf("%d BASE-VARIANT layers declared; select one explicitly", len(baseVariants))
		}
		return nil, fmt.Errorf("no ECU-VARIANT or BASE-VARIANT layers are declared")
	}

	var matched []*rawLayer
	for _, layer := range doc.index.layers {
		if layer.info.ShortName == shortName {
			matched = append(matched, layer)
		}
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("diagnostic layer %q not found", shortName)
	}
	if len(matched) > 1 {
		return nil, fmt.Errorf("diagnostic layer %q is ambiguous (%d matches)", shortName, len(matched))
	}
	return matched[0], nil
}

func parsePDXIndex(source string, f *zip.File) (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", fmt.Errorf("open index.xml: %w", err)
	}
	defer rc.Close()
	root, err := decodeXML(source, rc)
	if err != nil {
		return "", err
	}
	if root.Name != "CATALOG" {
		return "", sourceError(source, invalidf("index.xml root element is %s, want CATALOG", root.Name))
	}
	return root.ChildText("SHORT-NAME"), nil
}

func parseODXReader(source string, r io.Reader) (rawCategory, *Diagnostic, error) {
	root, err := decodeXML(source, r)
	if err != nil {
		return rawCategory{}, nil, err
	}
	if root.Name != "ODX" {
		return rawCategory{}, nil, sourceError(source, invalidf("root element is %s, want ODX", root.Name))
	}
	if len(root.Children) != 1 {
		return rawCategory{}, nil, sourceError(source, invalidf("ODX root has %d category elements, want 1", len(root.Children)))
	}
	catNode := root.Children[0]
	modelVersion := strings.TrimSpace(root.Attr("MODEL-VERSION"))
	if modelVersion == "" {
		modelVersion = "2.2.0"
	}
	shortName := catNode.ChildText("SHORT-NAME")
	cat := rawCategory{
		source:       source,
		modelVersion: modelVersion,
		tag:          catNode.Name,
		shortName:    shortName,
		node:         catNode,
	}
	switch catNode.Name {
	case "DIAG-LAYER-CONTAINER", "COMPARAM-SPEC", "COMPARAM-SUBSET":
		return cat, nil, nil
	case "FLASH", "ECU-CONFIG", "VEHICLE-INFO-SPEC", "FUNCTION-DICTIONARY", "MULTIPLE-ECU-JOB-SPEC":
		diag := &Diagnostic{
			Path:    source,
			Source:  extractMetadata(catNode),
			Kind:    DiagnosticDocument,
			Message: sourceError(source, unsupportedf("ODX category %s is outside the supported subset", catNode.Name)).Error(),
		}
		return cat, diag, nil
	default:
		return rawCategory{}, nil, sourceError(source, invalidf("unknown ODX category %q", catNode.Name))
	}
}

func decodeXML(source string, r io.Reader) (*xmldoc.Element, error) {
	root, err := xmldoc.Decode(r, odxXMLOptions)
	if err == nil {
		return root, nil
	}
	switch {
	case errors.Is(err, xmldoc.ErrInvalid):
		return nil, sourceError(source, &definitionError{kind: ErrInvalid, err: err})
	case errors.Is(err, xmldoc.ErrUnsupported):
		return nil, sourceError(source, &definitionError{kind: ErrUnsupported, err: err})
	default:
		return nil, sourceError(source, err)
	}
}

func extractMetadata(node *xmldoc.Element) Metadata {
	if node == nil {
		return Metadata{}
	}
	return Metadata{
		ID:          node.Attr("ID"),
		ShortName:   node.ChildText("SHORT-NAME"),
		LongName:    node.ChildText("LONG-NAME"),
		Description: node.Child("DESC").RichText(),
	}
}

func sourceError(source string, err error) error {
	if source == "" {
		source = "input"
	}
	return fmt.Errorf("odx: %s: %w", source, err)
}

type definitionError struct {
	kind error
	err  error
}

func (e *definitionError) Error() string   { return e.err.Error() }
func (e *definitionError) Unwrap() []error { return []error{e.kind, e.err} }

func invalidf(format string, args ...any) error {
	return &definitionError{kind: ErrInvalid, err: fmt.Errorf(format, args...)}
}

func unsupportedf(format string, args ...any) error {
	return &definitionError{kind: ErrUnsupported, err: fmt.Errorf(format, args...)}
}

func isODX20(version string) bool {
	return strings.HasPrefix(version, "2.0") || strings.HasPrefix(version, "2.1")
}

// recordingReaderAt captures the first non-EOF read error from an underlying
// io.ReaderAt so archive format errors are not conflated with I/O failures.
type recordingReaderAt struct {
	reader io.ReaderAt
	err    error
}

func (r *recordingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.reader.ReadAt(p, off)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}

// isSupportedVersion reports whether modelVersion is one of the known ODX 2.x
// versions. Unknown versions are still parsed best-effort.
func isKnownModelVersion(version string) bool {
	return slices.Contains([]string{"2.0.0", "2.0.1", "2.1.0", "2.2.0"}, version)
}
