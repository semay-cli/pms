// Package xmljson converts arbitrary XML (e.g. SOAP responses) into the JSON
// tree used by the workflow context so downstream stages can pick fields with
// the same dot/JSONPath syntax as REST responses.
//
// Conventions:
//   - namespace prefixes are dropped (soap:Envelope -> Envelope)
//   - attributes become "@name" keys
//   - text of an element with attributes/children becomes "#text"
//   - leaf elements become scalars (numbers / booleans are auto-typed)
//   - repeated sibling elements become arrays
package xmljson

import (
	"bytes"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
)

type node struct {
	name     string
	attrs    map[string]any
	children []*node
	text     strings.Builder
}

// Convert parses XML bytes into map[string]any keyed by the root element name.
func Convert(data []byte) (map[string]any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	root := &node{name: "#root"}
	stack := []*node{root}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &node{name: t.Name.Local, attrs: map[string]any{}}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
					continue
				}
				n.attrs["@"+a.Name.Local] = typed(a.Value)
			}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, n)
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			stack[len(stack)-1].text.Write(t)
		}
	}
	out := map[string]any{}
	for _, c := range root.children {
		addChild(out, c.name, toValue(c))
	}
	return out, nil
}

func toValue(n *node) any {
	text := strings.TrimSpace(n.text.String())
	if len(n.children) == 0 && len(n.attrs) == 0 {
		return typed(text)
	}
	m := map[string]any{}
	for k, v := range n.attrs {
		m[k] = v
	}
	for _, c := range n.children {
		addChild(m, c.name, toValue(c))
	}
	if text != "" {
		m["#text"] = typed(text)
	}
	return m
}

func addChild(m map[string]any, name string, v any) {
	if existing, ok := m[name]; ok {
		if arr, isArr := existing.([]any); isArr {
			m[name] = append(arr, v)
		} else {
			m[name] = []any{existing, v}
		}
		return
	}
	m[name] = v
}

func typed(s string) any {
	if s == "" {
		return ""
	}
	if s == "true" || s == "false" {
		return s == "true"
	}
	// keep identifiers with leading zeros as strings (e.g. "00123")
	if len(s) > 1 && s[0] == '0' && s[1] != '.' {
		return s
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return s
}

// SOAPBody returns the content of Envelope.Body when present (the part users
// actually want to map), otherwise the whole document.
func SOAPBody(doc map[string]any) any {
	env, ok := doc["Envelope"].(map[string]any)
	if !ok {
		return doc
	}
	if body, ok := env["Body"]; ok {
		return body
	}
	return env
}

// SOAPFault returns the fault string when the body contains a Fault element.
func SOAPFault(body any) (string, bool) {
	m, ok := body.(map[string]any)
	if !ok {
		return "", false
	}
	f, ok := m["Fault"]
	if !ok {
		return "", false
	}
	if fm, ok := f.(map[string]any); ok {
		for _, k := range []string{"faultstring", "Reason", "faultcode"} {
			if v, ok := fm[k]; ok {
				if rm, ok := v.(map[string]any); ok {
					if t, ok := rm["Text"]; ok {
						return toString(t), true
					}
				}
				return toString(v), true
			}
		}
	}
	return "SOAP Fault", true
}

func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case map[string]any:
		if x, ok := t["#text"]; ok {
			return toString(x)
		}
	}
	return ""
}
