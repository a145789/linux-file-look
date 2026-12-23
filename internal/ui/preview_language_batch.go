package ui

import (
	"strings"

	"github.com/egoist/mygo/ui/editor"
)

// --- Batch --------------------------------------------------------------

// batchWords are the commands and switches of Windows batch files. The
// language is case-insensitive, so tokenizeBatch looks them up lower-cased.
var batchWords = func() map[string]editor.TokenKind {
	words := map[string]editor.TokenKind{}
	addPreviewWords(words, editor.TokenKeyword, `
		call cd chdir choice cls cmd color copy date defined del dir echo else
		endlocal erase errorlevel exist exit for goto if in md mkdir move not
		path pause popd pushd rd ren rename rmdir set setlocal shift start
		time timeout title type ver verify vol where xcopy robocopy findstr
		find more sort tasklist taskkill sc net attrib powershell pwsh
		enabledelayedexpansion disabledelayedexpansion do`)
	addPreviewWords(words, editor.TokenConstant, `on off true false nul`)
	return words
}()

// maxBatchWordLen bounds all keys in batchWords ("disabledelayedexpansion" is 23 bytes).
const maxBatchWordLen = 23

func isBatchWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isBatchWordByte(c byte) bool {
	return isBatchWordStart(c) || (c >= '0' && c <= '9') || c == '-'
}

func isBatchVarByte(c byte) bool {
	return isBatchWordByte(c) || c == '~' || c == '$'
}

func isBatchOp(c byte) bool {
	return strings.IndexByte("=+-*/%<>|&^!", c) >= 0
}

func lowerBatchWord(src string, buf *[24]byte) ([]byte, bool) {
	if len(src) > maxBatchWordLen {
		return nil, false
	}
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return buf[:len(src)], true
}

func emitBatchToken(toks []editor.Token, lastEnd, start, end int, kind editor.TokenKind) ([]editor.Token, int) {
	if start < lastEnd {
		start = lastEnd
	}
	if end <= start {
		return toks, lastEnd
	}
	if start > lastEnd {
		toks = append(toks, editor.Token{End: start, Kind: editor.TokenText})
	}
	return append(toks, editor.Token{End: end, Kind: kind}), end
}

// batchVariableEnd returns the end of the variable reference at line[i],
// or i when there is none: %NAME%, %1, %*, %~dp0, %%i and !NAME!.
func batchVariableEnd(line string, i int) int {
	c := line[i]
	n := len(line)
	j := i + 1
	if j >= n {
		return i
	}
	if c == '%' && line[j] == '%' {
		j++
		for j < n && isBatchWordByte(line[j]) {
			j++
		}
		return j
	}
	if !isBatchVarByte(line[j]) && line[j] != '*' {
		return i
	}
	for j < n && (isBatchVarByte(line[j]) || line[j] == '*' || line[j] == ',' || line[j] == ':') {
		j++
	}
	if j < n && line[j] == c {
		j++
	}
	return j
}

// tokenizeBatch colours a batch line: comments (:: and REM), quoted
// strings, %variables%, keywords, numbers and operators. It keeps no state
// between lines; batch has no multiline tokens this preview needs to follow.
//
// editor.Token{End: n, Kind: k} paints the contiguous range from the previous
// token's End to n, so every gap between coloured tokens must be emitted as
// TokenText: otherwise the next coloured token would paint across the plain
// words and whitespace before it. lastEnd tracks the end of the last emitted
// token; emitBatchToken fills any gap with TokenText before appending the
// coloured range, and the tail is flushed at the end of the line.
func tokenizeBatch(line string, _ uint64, toks []editor.Token) ([]editor.Token, uint64) {
	n := len(line)
	lastEnd := 0

	labelStart := 0
	for labelStart < n && (line[labelStart] == ' ' || line[labelStart] == '\t') {
		labelStart++
	}
	if labelStart < n && line[labelStart] == ':' && !(labelStart+1 < n && line[labelStart+1] == ':') {
		// A label line, such as :build; leading indentation stays plain text.
		toks, lastEnd = emitBatchToken(toks, lastEnd, 0, labelStart, editor.TokenText)
		toks, _ = emitBatchToken(toks, lastEnd, labelStart, n, editor.TokenProperty)
		return toks, 0
	}

	var wordBuf [24]byte
	// atCmdStart is true while the next word is in command position: at the
	// start of a line, after &, | or (, and after else/do. Only there do REM
	// and :: start a comment; "echo rem" is an argument, not a comment, and
	// "set FOO=bar :: note" keeps ":: note" as the value.
	atCmdStart := true
	for i := 0; i < n; {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == ':' && i+1 < n && line[i+1] == ':' && atCmdStart:
			// :: at command position is a comment to the end of the line.
			toks, _ = emitBatchToken(toks, lastEnd, i, n, editor.TokenComment)
			return toks, 0
		case c == '"':
			j := i + 1
			for j < n && line[j] != '"' {
				j++
			}
			if j < n {
				j++
			}
			toks, lastEnd = emitBatchToken(toks, lastEnd, i, j, editor.TokenString)
			i = j
			atCmdStart = false
		case c == '%' || c == '!':
			if j := batchVariableEnd(line, i); j > i {
				toks, lastEnd = emitBatchToken(toks, lastEnd, i, j, editor.TokenVariable)
				i = j
				atCmdStart = false
				continue
			}
			// A lone % or ! is plain text; the surrounding gap carries it.
			i++
		case isBatchWordStart(c):
			j := i + 1
			for j < n && isBatchWordByte(line[j]) {
				j++
			}
			if lower, ok := lowerBatchWord(line[i:j], &wordBuf); ok {
				word := string(lower)
				if word == "rem" && atCmdStart {
					toks, _ = emitBatchToken(toks, lastEnd, i, n, editor.TokenComment)
					return toks, 0
				}
				if kind, found := batchWords[word]; found {
					toks, lastEnd = emitBatchToken(toks, lastEnd, i, j, kind)
					// else/do introduce another command; every other keyword
					// (including echo and set) is followed by arguments.
					atCmdStart = word == "do" || word == "else"
				} else {
					atCmdStart = false
				}
			} else {
				atCmdStart = false
			}
			i = j
		case c >= '0' && c <= '9':
			j := i + 1
			for j < n && line[j] >= '0' && line[j] <= '9' {
				j++
			}
			toks, lastEnd = emitBatchToken(toks, lastEnd, i, j, editor.TokenNumber)
			i = j
			atCmdStart = false
		case isBatchOp(c):
			hasAmpOrPipe := c == '&' || c == '|'
			j := i + 1
			for j < n && isBatchOp(line[j]) {
				if line[j] == '&' || line[j] == '|' {
					hasAmpOrPipe = true
				}
				j++
			}
			toks, lastEnd = emitBatchToken(toks, lastEnd, i, j, editor.TokenOperator)
			if hasAmpOrPipe {
				atCmdStart = true
			}
			i = j
		case strings.IndexByte("()@,;", c) >= 0:
			toks, lastEnd = emitBatchToken(toks, lastEnd, i, i+1, editor.TokenPunctuation)
			switch c {
			case '(':
				atCmdStart = true
			case ')':
				atCmdStart = false
			}
			i++
		default:
			i++
		}
	}
	if lastEnd < n {
		toks = append(toks, editor.Token{End: n, Kind: editor.TokenText})
	}
	return toks, 0
}
