package cdd

import (
	"errors"
	"io"

	"github.com/tomrford/gocan/internal/xmldoc"
)

type element = xmldoc.Element

var cddXMLOptions = xmldoc.Options{
	RichTextRoot: "TUV",
	BlockTags:    []string{"PARA"},
	BreakTags:    []string{"BR"},
}

func decodeXML(name string, r io.Reader) (*element, error) {
	root, err := xmldoc.Decode(r, cddXMLOptions)
	if err == nil {
		return root, nil
	}
	switch {
	case errors.Is(err, xmldoc.ErrInvalid):
		return nil, sourceError(name, &definitionError{kind: ErrInvalid, err: err})
	case errors.Is(err, xmldoc.ErrUnsupported):
		return nil, sourceError(name, &definitionError{kind: ErrUnsupported, err: err})
	default:
		return nil, sourceError(name, err)
	}
}
