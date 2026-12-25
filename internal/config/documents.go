package config

import (
	"bytes"
	"errors"
	"io"

	"github.com/knadh/koanf/v2"
	yamlv3 "go.yaml.in/yaml/v3"
)

// oneDocument is a YAML parser that refuses settings after a second "---",
// which the wrapped parser would ignore.
type oneDocument struct{ koanf.Parser }

// Unmarshal parses the only document in content.
func (p oneDocument) Unmarshal(content []byte) (map[string]any, error) {
	values, err := p.Parser.Unmarshal(content)
	if err != nil {
		return nil, err
	}
	dec := yamlv3.NewDecoder(bytes.NewReader(content))
	for first := true; ; first = false {
		var doc yamlv3.Node
		switch err := dec.Decode(&doc); {
		case errors.Is(err, io.EOF):
			return values, nil
		case err != nil:
			return nil, err
		case !first && !emptyDocument(doc):
			return nil, errors.New("file has more than one YAML document; merge them into one")
		}
	}
}

func emptyDocument(doc yamlv3.Node) bool {
	return len(doc.Content) == 0 || doc.Content[0].Tag == "!!null"
}
