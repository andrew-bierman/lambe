package ops

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type plistValue struct {
	kind    string
	str     string
	boolean bool
	integer int64
	array   []plistValue
	dict    map[string]plistValue
}

func (v plistValue) asDict() (map[string]plistValue, bool) {
	if v.kind != "dict" {
		return nil, false
	}
	return v.dict, true
}

func (v plistValue) asString() (string, bool) {
	if v.kind != "string" {
		return "", false
	}
	return v.str, true
}

func (v plistValue) asBool() (bool, bool) {
	if v.kind != "bool" {
		return false, false
	}
	return v.boolean, true
}

func (v plistValue) asInt() (int64, bool) {
	if v.kind != "integer" {
		return 0, false
	}
	return v.integer, true
}

func (v plistValue) asStringArray() ([]string, bool) {
	if v.kind != "array" {
		return nil, false
	}
	out := make([]string, len(v.array))
	for i, item := range v.array {
		s, ok := item.asString()
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

func (v plistValue) asStringDict() (map[string]string, bool) {
	d, ok := v.asDict()
	if !ok {
		return nil, false
	}
	out := make(map[string]string, len(d))
	for key, item := range d {
		s, ok := item.asString()
		if !ok {
			return nil, false
		}
		out[key] = s
	}
	return out, true
}

func parsePlist(content string) (plistValue, error) {
	dec := xml.NewDecoder(strings.NewReader(content))
	dec.Strict = true
	for {
		tok, err := dec.Token()
		if err != nil {
			return plistValue{}, fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local != "plist" {
				return plistValue{}, fmt.Errorf("root element is <%s>, want <plist>", t.Name.Local)
			}
			value, err := parsePlistRoot(dec)
			if err != nil {
				return plistValue{}, err
			}
			return value, nil
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return plistValue{}, errors.New("unexpected text before <plist>")
			}
		case xml.Comment, xml.Directive, xml.ProcInst:
		default:
			return plistValue{}, errors.New("unexpected XML token before <plist>")
		}
	}
}

func parsePlistRoot(dec *xml.Decoder) (plistValue, error) {
	var value *plistValue
	for {
		tok, err := dec.Token()
		if err != nil {
			return plistValue{}, fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if value != nil {
				return plistValue{}, errors.New("<plist> must contain exactly one value")
			}
			parsed, err := parsePlistValue(dec, t)
			if err != nil {
				return plistValue{}, err
			}
			value = &parsed
		case xml.EndElement:
			if t.Name.Local != "plist" {
				return plistValue{}, fmt.Errorf("unexpected closing </%s>", t.Name.Local)
			}
			if value == nil {
				return plistValue{}, errors.New("<plist> is empty")
			}
			if err := expectPlistEOF(dec); err != nil {
				return plistValue{}, err
			}
			return *value, nil
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return plistValue{}, errors.New("unexpected text in <plist>")
			}
		case xml.Comment, xml.Directive, xml.ProcInst:
		default:
			return plistValue{}, errors.New("unexpected token in <plist>")
		}
	}
}

func expectPlistEOF(dec *xml.Decoder) error {
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return errors.New("unexpected text after </plist>")
			}
		case xml.Comment, xml.Directive, xml.ProcInst:
		default:
			return errors.New("unexpected content after </plist>")
		}
	}
}

func parsePlistValue(dec *xml.Decoder, start xml.StartElement) (plistValue, error) {
	switch start.Name.Local {
	case "dict":
		return parsePlistDict(dec)
	case "array":
		return parsePlistArray(dec)
	case "string":
		text, err := readPlistText(dec, "string")
		if err != nil {
			return plistValue{}, err
		}
		return plistValue{kind: "string", str: text}, nil
	case "true", "false":
		if err := expectPlistEnd(dec, start.Name.Local); err != nil {
			return plistValue{}, err
		}
		return plistValue{kind: "bool", boolean: start.Name.Local == "true"}, nil
	case "integer":
		text, err := readPlistText(dec, "integer")
		if err != nil {
			return plistValue{}, err
		}
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return plistValue{}, fmt.Errorf("invalid <integer> %q: %w", text, err)
		}
		return plistValue{kind: "integer", integer: n}, nil
	default:
		return plistValue{}, fmt.Errorf("unsupported plist element <%s>", start.Name.Local)
	}
}

func parsePlistDict(dec *xml.Decoder) (plistValue, error) {
	dict := make(map[string]plistValue)
	for {
		tok, err := dec.Token()
		if err != nil {
			return plistValue{}, fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local != "dict" {
				return plistValue{}, fmt.Errorf("unexpected closing </%s> in <dict>", t.Name.Local)
			}
			return plistValue{kind: "dict", dict: dict}, nil
		case xml.StartElement:
			if t.Name.Local != "key" {
				return plistValue{}, fmt.Errorf("<dict> expects <key>, got <%s>", t.Name.Local)
			}
			key, err := readPlistText(dec, "key")
			if err != nil {
				return plistValue{}, err
			}
			if key == "" {
				return plistValue{}, errors.New("empty <key> in plist dict")
			}
			if _, dup := dict[key]; dup {
				return plistValue{}, fmt.Errorf("duplicate key %q", key)
			}
			valueTok, err := nextPlistContent(dec)
			if err != nil {
				return plistValue{}, err
			}
			valueStart, ok := valueTok.(xml.StartElement)
			if !ok {
				return plistValue{}, fmt.Errorf("key %q is missing a value", key)
			}
			value, err := parsePlistValue(dec, valueStart)
			if err != nil {
				return plistValue{}, err
			}
			dict[key] = value
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return plistValue{}, errors.New("unexpected text in <dict>")
			}
		case xml.Comment, xml.ProcInst:
		default:
			return plistValue{}, errors.New("unexpected token in <dict>")
		}
	}
}

func parsePlistArray(dec *xml.Decoder) (plistValue, error) {
	var items []plistValue
	for {
		tok, err := nextPlistContent(dec)
		if err != nil {
			return plistValue{}, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local != "array" {
				return plistValue{}, fmt.Errorf("unexpected closing </%s> in <array>", t.Name.Local)
			}
			return plistValue{kind: "array", array: items}, nil
		case xml.StartElement:
			item, err := parsePlistValue(dec, t)
			if err != nil {
				return plistValue{}, err
			}
			items = append(items, item)
		}
	}
}

func nextPlistContent(dec *xml.Decoder) (xml.Token, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return nil, errors.New("unexpected text in plist container")
			}
		case xml.Comment, xml.ProcInst:
		default:
			return tok, nil
		}
	}
}

func readPlistText(dec *xml.Decoder, element string) (string, error) {
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			b.Write(t)
		case xml.EndElement:
			if t.Name.Local != element {
				return "", fmt.Errorf("unexpected closing </%s> in <%s>", t.Name.Local, element)
			}
			return b.String(), nil
		case xml.Comment:
		default:
			return "", fmt.Errorf("nested element inside <%s>", element)
		}
	}
}

func expectPlistEnd(dec *xml.Decoder, element string) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local != element {
				return fmt.Errorf("unexpected closing </%s> in <%s>", t.Name.Local, element)
			}
			return nil
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return fmt.Errorf("<%s> must not contain text", element)
			}
		case xml.Comment:
		default:
			return fmt.Errorf("<%s> must not contain nested elements", element)
		}
	}
}
