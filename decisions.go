package main

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The counters of calls.go also tell which way the code went: how often an if
// was true, and how often a function returned false, None or Err.

// returned is for functions that return a bool, an Option or a Result.
type returned struct {
	Value string `json:"value"` // false, None or Err
	Count uint64 `json:"count"`
	Of    uint64 `json:"of"` // all calls
	// Whether all calls are known. Otherwise some returned the result of
	// another expression, and Count is the least that it can be.
	Certain bool `json:"certain"`
}

// condition is an if.
type condition struct {
	True uint64 `json:"true"`
	Of   uint64 `json:"of"`
}

var (
	ifWord       = regexp.MustCompile(`\bif\b`)
	returnWord   = regexp.MustCompile(`\breturn\b\s*`)
	functionWord = regexp.MustCompile(`\bfn\s+(?:r#)?\w+`)
	// A closure with a block, in which return only ends the closure
	closureStart = regexp.MustCompile(`(?:[(,=]|\bmove|\breturn)\s*\|[^|;{}]*\|\s*(?:->[^{;]*)?\{`)
	resultType   = regexp.MustCompile(`^->\s*(?:[\w:]+::)?(bool|Option|Result)\b`)
	failures     = map[string]*regexp.Regexp{
		"bool":   regexp.MustCompile(`^(?:(false)|true)$`),
		"Option": regexp.MustCompile(`^(?:(None)|Some\s*\(.*\))$`),
		"Result": regexp.MustCompile(`^(?:(Err)\s*\(.*\)|Ok\s*\(.*\))$`),
	}
	failureNames = map[string]string{"bool": "false", "Option": "None", "Result": "Err"}
)

// decisions returns both by line. calls is by the line where a function begins.
func decisions(source []byte, regions map[span]uint64, calls map[int]uint64) (map[int]*returned, map[int][]condition) {
	code := blankTexts(string(source))
	var starts []int // of the lines
	for i := 0; i <= len(code); i++ {
		if i == 0 || code[i-1] == '\n' {
			starts = append(starts, i)
		}
	}
	line := 0 // positions are mostly asked in order
	lineAt := func(at int) int {
		for line+1 < len(starts) && starts[line+1] <= at {
			line++
		}
		for starts[line] > at {
			line--
		}
		return line + 1
	}
	byLine := map[uint64][]span{}
	for s := range regions {
		for l := s.line; l <= min(s.endLine, uint64(len(starts))); l++ {
			byLine[l] = append(byLine[l], s)
		}
	}
	// The innermost region begins last.
	regionAt := func(at int) (found span, ok bool) {
		l := lineAt(at)
		column := uint64(at-starts[l-1]) + 1
		for _, s := range byLine[uint64(l)] {
			if s.contains(uint64(l), column) && (!ok || s.line > found.line || s.line == found.line && (s.column > found.column ||
				s.column == found.column && (s.endLine < found.endLine || s.endLine == found.endLine && s.endColumn < found.endColumn))) {
				found, ok = s, true
			}
		}
		return found, ok
	}

	sorted := slices.SortedFunc(maps.Keys(regions), span.compare)
	// Some blocks have a region with their braces. Others only have them for
	// their expressions, without return. So a block ran as often as the first
	// region in it.
	firstIn := func(from, to int) (span, bool) {
		l := lineAt(from)
		i, _ := slices.BinarySearchFunc(sorted, span{line: uint64(l), column: uint64(from-starts[l-1]) + 1}, span.compare)
		if i == len(sorted) || sorted[i].line > uint64(len(starts)) || starts[sorted[i].line-1]+int(sorted[i].column)-1 >= to {
			return span{}, false
		}
		return sorted[i], true
	}

	conditions := map[int][]condition{}
	for _, word := range ifWord.FindAllStringIndex(code, -1) {
		block := blockAfter(code, word[1])
		if block < 0 {
			continue
		}
		from := word[1] + len(code[word[1]:]) - len(strings.TrimLeft(code[word[1]:], " \t\r\n"))
		asked, ok := regionAt(from)
		taken, ok2 := firstIn(block, blockEnd(code, block))
		if ok && ok2 && asked != taken && regions[asked] > 0 && regions[taken] <= regions[asked] {
			l := lineAt(word[0])
			conditions[l] = append(conditions[l], condition{regions[taken], regions[asked]})
		}
	}

	results := map[int]*returned{}
	for _, word := range functionWord.FindAllStringIndex(code, -1) {
		l := lineAt(word[0])
		if calls[l] == 0 || results[l] != nil {
			continue
		}
		block := blockAfter(code, word[1])
		if block < 0 {
			continue
		}
		signature := code[word[1]:block]
		arrow := strings.LastIndex(signature, "->") // the arguments can have some too
		if arrow < 0 || strings.Count(signature[arrow:], ")") > strings.Count(signature[arrow:], "(") {
			continue
		}
		kind := resultType.FindStringSubmatch(signature[arrow:])
		if kind == nil {
			continue
		}
		end := blockEnd(code, block)
		body := []byte(code[block+1 : end])
		blank := func(from, to int) {
			for i := from; i < to; i++ {
				if body[i] != '\n' {
					body[i] = ' '
				}
			}
		}
		for _, inner := range functionWord.FindAllIndex(body, -1) {
			if b := blockAfter(string(body), inner[1]); b >= 0 {
				blank(inner[0], min(len(body), blockEnd(string(body), b)+1))
			}
		}
		for _, closure := range closureStart.FindAllIndex(body, -1) {
			if body[closure[1]-1] == '{' {
				blank(closure[1], blockEnd(string(body), closure[1]-1))
			}
		}
		text := string(body)
		r := &returned{Value: failureNames[kind[1]], Of: calls[l]}
		known := uint64(0)
		add := func(at int, expression string) {
			value := failures[kind[1]].FindStringSubmatch(strings.Join(strings.Fields(expression), " "))
			region, ok := regionAt(block + 1 + at)
			if value == nil || !ok {
				return
			}
			known += regions[region]
			if value[1] != "" {
				r.Count += regions[region]
			}
		}
		for _, word := range returnWord.FindAllStringIndex(text, -1) {
			add(word[1], text[word[1]:word[1]+expressionEnd(text[word[1]:])])
		}
		// The last expression, if it has no semicolon. It can only be one of
		// these if it comes after a statement or block.
		tail := strings.TrimRight(text, " \t\r\n")
		if from := strings.LastIndexAny(tail, ";}\n") + 1; from < len(tail) {
			begin := from + len(tail[from:]) - len(strings.TrimLeft(tail[from:], " \t\r\n"))
			add(begin, tail[begin:])
		}
		if r.Certain = known == r.Of; (r.Certain || r.Count > 0) && r.Count <= r.Of {
			results[l] = r
		}
	}
	return results, conditions
}

// expressionEnd returns where the expression at the beginning ends.
func expressionEnd(code string) int {
	depth := 0
	for i := 0; i < len(code); i++ {
		switch code[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth--; depth < 0 {
				return i
			}
		case ';', ',':
			if depth == 0 {
				return i
			}
		}
	}
	return len(code)
}

// blockAfter returns the position of the next {, outside of parentheses, or -1
// if a statement or the arm of a match ends before.
func blockAfter(code string, from int) int {
	depth := 0
	for i := from; i < len(code); i++ {
		switch code[i] {
		case '(', '[':
			depth++
		case ')', ']':
			if depth--; depth < 0 {
				return -1
			}
		case '{':
			if depth == 0 {
				return i
			}
			i = blockEnd(code, i)
		case ';', '}':
			if depth == 0 {
				return -1
			}
		case '=':
			if depth == 0 && strings.HasPrefix(code[i:], "=>") {
				return -1
			}
		}
	}
	return -1
}

// blockEnd returns the position of the } for the { at from.
func blockEnd(code string, from int) int {
	depth := 0
	for i := from; i < len(code); i++ {
		switch code[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(code)
}

// blankTexts replaces comments, and what is in strings and characters, with
// spaces. Everything else of the Rust source stays where it is.
func blankTexts(source string) string {
	code := []byte(source)
	blank := func(from, to int) int {
		to = min(to, len(code))
		for i := from; i < to; i++ {
			if code[i] != '\n' {
				code[i] = ' '
			}
		}
		return to
	}
	end := func(from int, text string) int { // the position after it
		if i := strings.Index(source[min(from, len(source)):], text); i >= 0 {
			return from + i + len(text)
		}
		return len(source)
	}
	for i := 0; i < len(source); i++ {
		switch source[i] {
		case '/':
			if strings.HasPrefix(source[i:], "//") {
				i = blank(i, end(i, "\n")) - 1
			} else if strings.HasPrefix(source[i:], "/*") {
				depth, to := 1, i+2 // they nest
				for depth > 0 && to < len(source) {
					switch {
					case strings.HasPrefix(source[to:], "/*"):
						depth, to = depth+1, to+2
					case strings.HasPrefix(source[to:], "*/"):
						depth, to = depth-1, to+2
					default:
						to++
					}
				}
				i = blank(i, to) - 1
			}
		case '"':
			hashes := i
			for hashes > 0 && source[hashes-1] == '#' {
				hashes--
			}
			if hashes > 0 && source[hashes-1] == 'r' { // without escapes
				closing := `"` + source[hashes:i]
				i = blank(i+1, end(i+1, closing)-len(closing)) + len(closing) - 1
				break
			}
			to := i + 1
			for to < len(source) && source[to] != '"' {
				if source[to] == '\\' {
					to++
				}
				to++
			}
			i = blank(i+1, to)
		case '\'': // a character, or a lifetime
			if strings.HasPrefix(source[i+1:], `\`) {
				i = blank(i+1, end(i+3, "'")-1)
			} else if n := strings.IndexByte(source[i+1:min(len(source), i+6)], '\''); n > 0 && len([]rune(source[i+1:i+1+n])) == 1 {
				i = blank(i+1, i+1+n)
			}
		}
	}
	return string(code)
}
