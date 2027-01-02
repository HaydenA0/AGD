package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// rustTests returns the names of the tests in a crate, such as
// "shape::tests::area", in the order of the source. It reads the source,
// because asking the test program needs a build first. So tests that a macro
// makes are missing.
func rustTests(crate string) []string {
	c := &testCollector{seen: map[string]bool{}}
	c.file(crate, filepath.Dir(crate), "")
	return c.names
}

type testCollector struct {
	names []string
	seen  map[string]bool           // files
	visit func(path, source string) // called for every file, if it isn't nil
}

// file collects the tests of a file. The files of its modules are in folder.
func (c *testCollector) file(path, folder, module string) {
	if c.seen[path] {
		return
	}
	c.seen[path] = true
	source, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if c.visit != nil {
		c.visit(path, string(source))
	}
	tokens, _ := rustTokens(string(source))
	at := func(i int) string {
		if i < len(tokens) {
			return tokens[i]
		}
		return ""
	}
	// end returns the index of the bracket that closes the one at i.
	end := func(i int) int {
		depth := 0
		for ; i < len(tokens); i++ {
			switch tokens[i] {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth--; depth <= 0 {
					return i
				}
			}
		}
		return i
	}
	modules := []string{}     // the inline ones that are open
	blocks := []bool{}        // the open braces, and whether each is a module
	isTest, file := false, "" // from the attributes of the next item
	for i := 0; i < len(tokens); i++ {
		switch token := tokens[i]; {
		case token == "#" && (at(i+1) == "[" || at(i+1) == "!" && at(i+2) == "["):
			open := i + 1
			if at(open) == "!" {
				open++
			}
			last := open + 1
			for at(last+1) == ":" && at(last+2) == ":" {
				last += 3
			}
			if at(last) == "test" { // also #[tokio::test]
				isTest = true
			}
			if at(last) == "path" && at(last+1) == "=" {
				file = strings.Trim(at(last+2), `"`)
			}
			i = end(open)
		case token == "macro_rules" && at(i+1) == "!":
			i = end(i + 3)
		case token == "fn":
			if isTest && isIdentifier(at(i+1)) {
				c.names = append(c.names, module+strings.Join(append(slices.Clone(modules), at(i+1)), "::"))
			}
			isTest = false
		case token == "mod" && isIdentifier(at(i+1)) && at(i+2) == "{":
			modules = append(modules, at(i+1))
			blocks = append(blocks, true)
			isTest, file = false, ""
			i += 2
		case token == "mod" && isIdentifier(at(i+1)) && at(i+2) == ";":
			name := strings.TrimPrefix(at(i+1), "r#")
			inside := module + strings.Join(append(slices.Clone(modules), name), "::") + "::"
			parent := filepath.Join(append([]string{folder}, modules...)...)
			if file != "" {
				if len(modules) == 0 {
					parent = filepath.Dir(path)
				}
				target := filepath.Join(parent, file)
				c.file(target, filepath.Dir(target), inside)
			} else if target := filepath.Join(parent, name+".rs"); isFile(target) {
				c.file(target, filepath.Join(parent, name), inside)
			} else {
				c.file(filepath.Join(parent, name, "mod.rs"), filepath.Join(parent, name), inside)
			}
			isTest, file = false, ""
			i += 2
		case token == "{":
			blocks = append(blocks, false)
			isTest, file = false, ""
		case token == "}":
			if n := len(blocks); n > 0 {
				if blocks[n-1] {
					modules = modules[:len(modules)-1]
				}
				blocks = blocks[:n-1]
			}
			isTest, file = false, ""
		case token == ";":
			isTest, file = false, ""
		}
	}
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isIdentifier(token string) bool {
	r, _ := utf8.DecodeRuneInString(token)
	return r == '_' || unicode.IsLetter(r)
}

// rustTokens splits source into words, string literals and single other
// characters, and where each one begins. Comments are left out.
func rustTokens(source string) (tokens []string, offsets []int) {
	word := func(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	for i := 0; i < len(source); {
		rest := source[i:]
		r, size := utf8.DecodeRuneInString(rest)
		n := size
		switch {
		case unicode.IsSpace(r):
			i += n
			continue
		case strings.HasPrefix(rest, "//"):
			if n = strings.IndexByte(rest, '\n'); n < 0 {
				n = len(rest)
			}
			i += n
			continue
		case strings.HasPrefix(rest, "/*"): // these can be nested
			depth := 1
			for n = 2; n < len(rest) && depth > 0; {
				switch {
				case strings.HasPrefix(rest[n:], "/*"):
					depth++
					n += 2
				case strings.HasPrefix(rest[n:], "*/"):
					depth--
					n += 2
				default:
					n++
				}
			}
			i += n
			continue
		case r == '"':
			n = quotedLength(rest, '"')
		case r == '\'':
			// A character, unless it is a lifetime such as 'a
			next, width := utf8.DecodeRuneInString(rest[1:])
			if next == '\\' || strings.HasPrefix(rest[1+width:], "'") {
				n = quotedLength(rest, '\'')
			}
		case word(r):
			if n = strings.IndexFunc(rest, func(r rune) bool { return !word(r) }); n < 0 {
				n = len(rest)
			}
			after := rest[n:]
			hashes := len(after) - len(strings.TrimLeft(after, "#"))
			switch prefix := rest[:n]; {
			case strings.HasSuffix(prefix, "r") && len(prefix) <= 2 && strings.HasPrefix(after[hashes:], `"`):
				// A raw string: r"..." or br#"..."#
				closing := `"` + strings.Repeat("#", hashes)
				start := n + hashes + 1
				if length := strings.Index(rest[start:], closing); length >= 0 {
					n = start + length + len(closing)
				} else {
					n = len(rest)
				}
			case prefix == "r" && hashes == 1: // a raw name: r#mod
				length := strings.IndexFunc(after[1:], func(r rune) bool { return !word(r) })
				if length < 0 {
					length = len(after) - 1
				}
				n += 1 + length
			}
		}
		tokens, offsets = append(tokens, rest[:n]), append(offsets, i)
		i += n
	}
	return tokens, offsets
}

// quotedLength returns the length of the literal that s starts with.
func quotedLength(s string, quote byte) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case quote:
			return i + 1
		}
	}
	return len(s)
}
