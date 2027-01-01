package main

import (
	"regexp"
	"strings"
)

var rustFunction = regexp.MustCompile(`\bfn\s+(?:r#)?(\w+)`)

// functionText returns the function that begins on the line, up to its closing
// brace. It knows enough of C and Rust to skip braces in texts and comments.
func functionText(lines []string, line int) string {
	const longest = 5000
	text := strings.Join(lines[line-1:min(len(lines), line-1+longest)], "\n")
	until := func(from int, end string) int {
		if i := strings.Index(text[min(from, len(text)):], end); i >= 0 {
			return from + i + len(end)
		}
		return len(text)
	}
	braces, brackets := 0, 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '/':
			if strings.HasPrefix(text[i:], "//") {
				i = until(i, "\n") - 1
			} else if strings.HasPrefix(text[i:], "/*") {
				i = until(i+2, "*/") - 1
			}
		case '"':
			// r"..." and r#"..."# have no escapes.
			hashes := i
			for hashes > 0 && text[hashes-1] == '#' {
				hashes--
			}
			if hashes > 0 && text[hashes-1] == 'r' {
				i = until(i+1, `"`+text[hashes:i]) - 1
				break
			}
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		case '\'': // a character, or a lifetime of Rust
			if strings.HasPrefix(text[i+1:], `\`) {
				i = until(i+3, "'") - 1
			} else if end := strings.IndexByte(text[i+1:min(len(text), i+6)], '\''); end > 0 && len([]rune(text[i+1:i+1+end])) == 1 {
				i += end + 1
			}
		case '(', '[':
			brackets++
		case ')', ']':
			brackets--
		case '{':
			braces++
		case '}':
			if braces--; braces <= 0 {
				return text[:i+1]
			}
		case ';':
			if braces == 0 && brackets == 0 { // only a declaration
				return text[:i+1]
			}
		}
	}
	return lines[line-1]
}
