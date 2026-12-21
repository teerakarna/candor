package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	yaml "go.yaml.in/yaml/v3"
)

// replaceYAMLPath replaces the scalar at the dot-separated path within a YAML file and returns the
// file and the value the path held before. Only the bytes of that scalar change, so a reviewer sees
// a one-line diff and the file keeps the formatting its maintainers rely on.
func replaceYAMLPath(data []byte, path, value string) ([]byte, string, error) {
	// A file can hold several documents, and the path must be in exactly one of them.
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
			return nil, "", fmt.Errorf("parsing yaml: %w", err)
		}
		// A document that follows "..." without a "---" is not split off, and would go unsearched.
		var extra yaml.Node
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, "", fmt.Errorf("parsing yaml: a document after \"...\" must start with \"---\"")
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
			return nil, "", fmt.Errorf("yaml path %q is in more than one document", path)
		}
		at, node, doc = i, found, d
	}
	if node == nil {
		if firstErr == nil {
			return nil, "", fmt.Errorf("empty yaml document")
		}
		return nil, "", firstErr
	}

	previous := scalarText(node)
	patched, err := replaceScalar(parts[at], node, value)
	if err != nil {
		return nil, "", fmt.Errorf("replacing the value at %q: %w", path, err)
	}

	// The position and text of the old value come from the parser's marks, so check the result: the
	// patched document must be the old one with this one value changed.
	node.Kind, node.Tag, node.Value = yaml.ScalarNode, "!!str", value
	var got yaml.Node
	if err := yaml.Unmarshal(patched, &got); err != nil || !sameContent(&doc, &got) {
		return nil, "", fmt.Errorf("replacing the value at %q would change more than that value", path)
	}

	parts[at] = patched
	return bytes.Join(parts, nil), previous, nil
}

// replaceScalar writes value over the text of node in part, keeping the old quoting style.
func replaceScalar(part []byte, node *yaml.Node, value string) ([]byte, error) {
	start, err := offsetOf(part, node.Line, node.Column)
	if err != nil {
		return nil, err
	}
	end := start
	// A tag or an anchor comes before the value. The tag goes, because the new value is a string
	// whatever the old one was; the anchor stays.
	for end < len(part) && (part[end] == '!' || part[end] == '&') {
		n := bytes.IndexAny(part[end:], " \t\r\n")
		if n < 0 {
			return nil, errors.New("no value after its tag or anchor")
		}
		next := end + n + len(part[end+n:]) - len(bytes.TrimLeft(part[end+n:], " \t\r\n"))
		if part[end] == '&' {
			start = next
		}
		end = next
	}

	// The encoder quotes what would not read back as a string, including words such as "on" that
	// YAML 1.1 readers take as booleans.
	encoded, err := yaml.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encoding value: %w", err)
	}
	text := strings.TrimSuffix(string(encoded), "\n")

	rest := part[end:]
	switch {
	case node.Style&yaml.DoubleQuotedStyle != 0:
		n := closingQuote(rest, '"')
		if n < 0 {
			return nil, errors.New("no closing quote")
		}
		end += n
		text = strconv.Quote(value)
	case node.Style&yaml.SingleQuotedStyle != 0:
		n := closingQuote(rest, '\'')
		if n < 0 {
			return nil, errors.New("no closing quote")
		}
		end += n
		text = "'" + strings.ReplaceAll(value, "'", "''") + "'"
	case node.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		return nil, errors.New("it is a block scalar, not a value on one line")
	case node.Value == "":
		// "tag:" with nothing after it. The mark is right behind the colon.
		text = " " + text
	case bytes.HasPrefix(rest, []byte(node.Value)):
		end += len(node.Value)
	default:
		return nil, errors.New("its text was not found where the parser reported it")
	}
	return slices.Concat(part[:start], []byte(text), part[end:]), nil
}

// closingQuote returns the length of the quoted scalar text starts with, or -1.
func closingQuote(text []byte, quote byte) int {
	if len(text) == 0 || text[0] != quote {
		return -1
	}
	for i := 1; i < len(text); i++ {
		switch {
		case quote == '"' && text[i] == '\\':
			i++
		case text[i] == quote && quote == '\'' && i+1 < len(text) && text[i+1] == quote:
			i++
		case text[i] == quote:
			return i + 1
		}
	}
	return -1
}

// offsetOf turns the parser's line and column, both from 1 and the column in characters, into an
// offset in part.
func offsetOf(part []byte, line, column int) (int, error) {
	at := 0
	for range line - 1 {
		if at >= len(part) {
			return 0, errors.New("its line is outside the document")
		}
		at += len(nextLine(part, at))
	}
	// The parser does not count a byte order mark as a column.
	if bom := []byte("\uFEFF"); at == 0 && bytes.HasPrefix(part, bom) {
		at = len(bom)
	}
	for range column - 1 {
		if at >= len(part) {
			return 0, errors.New("its column is outside the document")
		}
		_, size := utf8.DecodeRune(part[at:])
		at += size
	}
	return at, nil
}

// sameContent reports whether two documents hold the same content, whatever their formatting.
func sameContent(a, b *yaml.Node) bool {
	return a.Kind == b.Kind && a.ShortTag() == b.ShortTag() && a.Value == b.Value && a.Anchor == b.Anchor &&
		slices.EqualFunc(a.Content, b.Content, sameContent)
}

// scalarText is node's value as a reader of the file sees it. An unquoted 1.10 is the number 1.1
// to Helm, so it is not the tag "1.10".
func scalarText(node *yaml.Node) string {
	switch node.ShortTag() {
	case "!!null":
		return ""
	case "!!float":
		var f float64
		if node.Decode(&f) == nil {
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
	case "!!int":
		var i int64
		if node.Decode(&i) == nil {
			return strconv.FormatInt(i, 10)
		}
	}
	return node.Value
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
