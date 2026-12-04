// Package xmldoc decodes XML documents into a lightweight read-only element
// tree with charset decoding and rich-text paragraph flattening.
package xmldoc

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"golang.org/x/text/encoding/charmap"
)

const xsiNamespace = "http://www.w3.org/2001/XMLSchema-instance"

var (
	// ErrInvalid indicates malformed XML or invalid document structure.
	ErrInvalid = errors.New("invalid XML")
	// ErrUnsupported indicates an unsupported XML encoding or version.
	ErrUnsupported = errors.New("unsupported XML")
)

// Options configures optional rich-text flattening while decoding.
type Options struct {
	// RichTextRoot names elements whose descendant text is flattened into the
	// element's text buffer (for example "TUV" in CDD or "DESC" in ODX).
	RichTextRoot string
	// BlockTags names descendant elements inside RichTextRoot that introduce
	// paragraph breaks before and after their content.
	BlockTags []string
	// BreakTags names descendant elements inside RichTextRoot that append a
	// paragraph break after their content.
	BreakTags []string
}

// Element is one XML element node in a decoded tree.
type Element struct {
	Name     string
	Attrs    []xml.Attr
	Children []*Element

	text   strings.Builder
	inText bool
}

// Decode decodes one XML document from r into an Element tree. Reader failures
// are returned directly; XML syntax/structure failures wrap ErrInvalid and
// unsupported XML versions or encodings wrap ErrUnsupported.
func Decode(r io.Reader, opts Options) (*Element, error) {
	input := &recordingReader{reader: r}
	decoder := xml.NewDecoder(input)
	// encoding/xml reports charset failures as plain text, so keep the
	// unsupported encoding error to classify the decode failure accurately.
	var charsetErr error
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(strings.TrimSpace(label)) {
		case "iso-8859-1", "iso8859-1", "latin1":
			return charmap.ISO8859_1.NewDecoder().Reader(input), nil
		case "windows-1252", "cp1252":
			return charmap.Windows1252.NewDecoder().Reader(input), nil
		default:
			charsetErr = fmt.Errorf("%w: unsupported XML encoding %q", ErrUnsupported, label)
			return nil, charsetErr
		}
	}

	var root *Element
	var stack []*Element
	seenToken := false
	for {
		token, err := decoder.Token()
		// A read can return data alongside an error, and the decoder may
		// report the partial data before surfacing the underlying read error.
		if input.err != nil {
			return nil, fmt.Errorf("read XML: %w", input.err)
		}
		if err == io.EOF {
			break
		}
		if charsetErr != nil {
			return nil, charsetErr
		}
		if err != nil {
			return nil, classifyXMLError(err)
		}
		switch token := token.(type) {
		case xml.StartElement:
			// The decoder allocates a fresh attribute slice for every start
			// element, so the element can keep it.
			node := &Element{Name: token.Name.Local, Attrs: token.Attr}
			if opts.RichTextRoot != "" {
				node.inText = node.Name == opts.RichTextRoot || (len(stack) > 0 && stack[len(stack)-1].inText)
			}
			if len(stack) == 0 {
				if root != nil {
					return nil, fmt.Errorf("%w: XML contains more than one root element", ErrInvalid)
				}
				root = node
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
			}
			stack = append(stack, node)
		case xml.CharData:
			if len(stack) != 0 {
				stack[len(stack)-1].text.Write(token)
			} else {
				trimmed := []byte(token)
				if !seenToken {
					trimmed = bytes.TrimPrefix(trimmed, []byte("\xef\xbb\xbf"))
				}
				if hasNonXMLWhitespace(trimmed) {
					return nil, fmt.Errorf("%w: XML contains unexpected character data outside root element", ErrInvalid)
				}
			}
		case xml.EndElement:
			node := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(stack) > 0 && stack[len(stack)-1].inText {
				parent := stack[len(stack)-1]
				isBlock := slices.Contains(opts.BlockTags, node.Name)
				isBreak := slices.Contains(opts.BreakTags, node.Name)
				if isBlock {
					parent.text.WriteString("\n\n")
				}
				parent.text.WriteString(node.text.String())
				if isBlock || isBreak {
					parent.text.WriteString("\n\n")
				}
			}
		}
		seenToken = true
	}
	if root == nil {
		return nil, fmt.Errorf("%w: XML contains no root element", ErrInvalid)
	}
	return root, nil
}

// hasNonXMLWhitespace reports whether data contains any byte outside the four
// XML 1.0 whitespace characters (S ::= (#x20 | #x9 | #xD | #xA)+).
func hasNonXMLWhitespace(data []byte) bool {
	for _, b := range data {
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return true
		}
	}
	return false
}

func classifyXMLError(err error) error {
	var syntaxErr *xml.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fmt.Errorf("%w: decode XML: %w", ErrInvalid, err)
	}
	return fmt.Errorf("%w: decode XML: %w", ErrUnsupported, err)
}

// maxEmptyReads bounds consecutive reads that return neither data nor an
// error, as bufio does.
const maxEmptyReads = 100

// recordingReader keeps the first reader failure, which the decoder may
// report only as malformed input. It fails a stalled reader itself, because a
// charset decoder between it and the XML decoder can retry indefinitely.
type recordingReader struct {
	reader io.Reader
	empty  int
	err    error
}

func (r *recordingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n == 0 && err == nil && len(p) > 0 {
		if r.empty++; r.empty >= maxEmptyReads {
			err = io.ErrNoProgress
		}
	} else {
		r.empty = 0
	}
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

// Attr returns the value of the attribute with local name, or "".
func (node *Element) Attr(name string) string {
	value, _ := node.Lookup(name)
	return value
}

// Lookup returns the attribute with local name. Namespaces are ignored, and the
// last attribute wins when several share a local name.
func (node *Element) Lookup(name string) (string, bool) {
	if node == nil {
		return "", false
	}
	for index := len(node.Attrs) - 1; index >= 0; index-- {
		if node.Attrs[index].Name.Local == name {
			return node.Attrs[index].Value, true
		}
	}
	return "", false
}

// XSIType returns the xsi:type attribute value when declared.
func (node *Element) XSIType() string {
	if node == nil {
		return ""
	}
	for index := len(node.Attrs) - 1; index >= 0; index-- {
		attr := node.Attrs[index]
		if attr.Name.Local == "type" && (attr.Name.Space == xsiNamespace || attr.Name.Space == "xsi") {
			return attr.Value
		}
	}
	return ""
}

// Child returns the first direct child with local name, or nil.
func (node *Element) Child(name string) *Element {
	if node == nil {
		return nil
	}
	for _, child := range node.Children {
		if child.Name == name {
			return child
		}
	}
	return nil
}

// ChildrenNamed returns all direct children with local name in document order.
func (node *Element) ChildrenNamed(name string) []*Element {
	if node == nil {
		return nil
	}
	var children []*Element
	for _, child := range node.Children {
		if child.Name == name {
			children = append(children, child)
		}
	}
	return children
}

// RawText returns the raw accumulated character data of node.
func (node *Element) RawText() string {
	if node == nil {
		return ""
	}
	return node.text.String()
}

// Text returns the whitespace-trimmed character data of node.
func (node *Element) Text() string {
	if node == nil {
		return ""
	}
	return strings.TrimSpace(node.text.String())
}

// ChildText returns the whitespace-trimmed text of the first direct child with
// local name, or "".
func (node *Element) ChildText(name string) string {
	return node.Child(name).Text()
}

// RichText normalizes flattened paragraph text collected under a RichTextRoot.
func (node *Element) RichText() string {
	if node == nil {
		return ""
	}
	var paragraphs []string
	for _, paragraph := range strings.Split(node.text.String(), "\n\n") {
		if text := strings.Join(strings.Fields(paragraph), " "); text != "" {
			paragraphs = append(paragraphs, text)
		}
	}
	return strings.Join(paragraphs, "\n\n")
}
