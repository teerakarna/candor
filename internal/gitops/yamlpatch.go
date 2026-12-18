package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// setYAMLPath replaces the scalar value at the dot-separated path within a YAML document,
// preserving everything else in the document (comments, key order, quoting style) exactly - it
// mutates one node in the parsed tree and re-serializes, rather than round-tripping through a
// generic map, which would lose formatting a real GitOps repo's maintainers rely on.
func setYAMLPath(data []byte, path, value string) ([]byte, error) {
	// A file can hold several documents. Only the one holding the path is re-serialized; the
	// others are kept byte for byte, so the proposal neither deletes nor reformats them.
	parts := splitDocuments(data)
	at := -1
	var node *yaml.Node
	var doc yaml.Node
	var firstErr error
	for i, part := range parts {
		var d yaml.Node
		// A document that does not parse could hold the path too, and patching only the other
		// copy would deploy mixed versions, so no proposal is safer than a partial one.
		dec := yaml.NewDecoder(bytes.NewReader(part))
		if err := dec.Decode(&d); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parsing yaml: %w", err)
		}
		// A document that follows "..." without a "---" is not split off, and would go unsearched.
		var extra yaml.Node
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parsing yaml: a document after \"...\" must start with \"---\"")
		}
		// Comments after "..." would be read into the document and written twice, once by the
		// encoder and once with the kept end, so take the document from the text before "...".
		if end := documentEndAt(part); end < len(part) {
			d = yaml.Node{}
			if err := yaml.Unmarshal(part[:end], &d); err != nil {
				return nil, fmt.Errorf("parsing yaml: %w", err)
			}
		}
		if len(d.Content) == 0 {
			continue
		}
		found, err := findScalar(d.Content[0], strings.Split(path, "."))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if node != nil {
			return nil, fmt.Errorf("yaml path %q is in more than one document", path)
		}
		at, node, doc = i, found, d
	}
	if node == nil {
		if firstErr == nil {
			return nil, fmt.Errorf("empty yaml document")
		}
		return nil, firstErr
	}

	node.Value = value
	// An image tag is a string. Keeping the old node's type would write "tag: !!float 1.25.4" over
	// an unquoted 1.25, which does not parse.
	node.Tag = "!!str"
	node.Style &^= yaml.TaggedStyle
	// The encoder quotes words such as "on", which YAML 1.1 readers take as booleans, only when it
	// encodes a Go string, so take its choice of quoting from there.
	var encoded yaml.Node
	if err := encoded.Encode(value); err != nil {
		return nil, fmt.Errorf("encoding value: %w", err)
	}
	if node.Style == 0 {
		node.Style = encoded.Style
	}

	patched, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("marshaling yaml: %w", err)
	}
	// Marshal writes neither the document's directives nor its "---" line, so put them back.
	patched = append(documentHeader(parts[at]), patched...)
	// Marshal writes "\n" line ends, so match a document that used "\r\n".
	if bytes.Contains(parts[at], []byte("\r\n")) {
		patched = bytes.ReplaceAll(patched, []byte("\n"), []byte("\r\n"))
	}
	// Nor its "..." end line, nor the next document's directives after that.
	patched = append(patched, documentEnd(parts[at])...)

	var out bytes.Buffer
	for i, part := range parts {
		if i == at {
			out.Write(patched)
		} else {
			out.Write(part)
		}
	}
	return out.Bytes(), nil
}

// splitDocuments cuts data before every line that starts a document. A "---" at the start of a
// line always starts one, even inside a block scalar, so no parse is needed to find them. Directive
// lines (%YAML, %TAG) stay with the document after them. Each part keeps its own marker line, and
// joining the parts gives data back unchanged.
func splitDocuments(data []byte) [][]byte {
	var parts [][]byte
	start, content, directives := 0, false, -1
	for i := 0; i < len(data); {
		line := nextLine(data, i)
		t := bytes.TrimSpace(line)
		switch {
		case isDocumentStart(line):
			if content {
				cut := i
				if directives >= 0 {
					cut = directives
				}
				parts = append(parts, data[start:cut])
				start = cut
			}
			content, directives = true, -1
		case len(line) > 0 && line[0] == '%':
			if directives < 0 {
				directives = i
			}
		case len(t) > 0 && t[0] != '#':
			content, directives = true, -1
		}
		i += len(line)
	}
	return append(parts, data[start:])
}

// documentHeader returns the directive lines and the "---" line that open part, written the way
// they were before the document's content.
func documentHeader(part []byte) []byte {
	var header []byte
	for i := 0; i < len(part); {
		line := nextLine(part, i)
		i += len(line)
		switch t := bytes.TrimSpace(line); {
		case isDocumentStart(line):
			return append(header, "---\n"...)
		case len(line) > 0 && line[0] == '%':
			header = append(append(header, bytes.TrimRight(line, "\r\n")...), '\n')
		case len(t) > 0 && t[0] != '#':
			return header
		}
	}
	return header
}

// documentEnd returns part from its "..." line on, or nothing if it has none.
func documentEnd(part []byte) []byte {
	return part[documentEndAt(part):]
}

// documentEndAt returns where part's "..." line starts, or len(part) if it has none.
func documentEndAt(part []byte) int {
	for i := 0; i < len(part); {
		line := nextLine(part, i)
		if isMarker(line, "...") {
			return i
		}
		i += len(line)
	}
	return len(part)
}

// nextLine returns the line of data that starts at i, with its newline.
func nextLine(data []byte, i int) []byte {
	if end := bytes.IndexByte(data[i:], '\n'); end >= 0 {
		return data[i : i+end+1]
	}
	return data[i:]
}

func isDocumentStart(line []byte) bool {
	return isMarker(line, "---")
}

// isMarker reports whether line starts with the three-character marker as a whole word.
func isMarker(line []byte, marker string) bool {
	return bytes.HasPrefix(line, []byte(marker)) && (len(line) == 3 || strings.ContainsRune(" \t\r\n", rune(line[3])))
}

// findScalar walks a mapping node by dot-path segments and returns the scalar node at the end.
func findScalar(node *yaml.Node, keys []string) (*yaml.Node, error) {
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a yaml mapping while resolving path %q, found kind %d", strings.Join(keys, "."), node.Kind)
	}

	key := keys[0]
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value != key {
			continue
		}
		value := node.Content[i+1]
		if len(keys) == 1 {
			if value.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("yaml path %q does not resolve to a scalar value", key)
			}
			return value, nil
		}
		return findScalar(value, keys[1:])
	}
	return nil, fmt.Errorf("yaml path segment %q not found", key)
}
