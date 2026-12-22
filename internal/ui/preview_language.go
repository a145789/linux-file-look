package ui

import (
	"path"
	"strings"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"
)

// This file widens the source preview's language coverage beyond the
// languages MyGo's ui/syntax carries. MyGo already highlights the mainstream
// languages (Go, JavaScript, TypeScript, JSON, Python, Rust, C/C++, Java,
// Shell, YAML, TOML, SQL, HTML, CSS, Ruby, PHP, Lua and more); the extra
// languages here are the script and configuration formats commonly found on
// Linux hosts that it does not know: PowerShell, Windows batch, Perl, AWK
// and dotenv files. A few extra names and shebang runtimes are mapped onto
// MyGo's built-ins as well.
//
// These are presentation-only definitions: they color the read-only preview
// and never execute, parse for semantics, or change the text.

var (
	previewPowerShell = newPreviewLanguage("PowerShell", powerShellRules(),
		[]string{".ps1", ".psm1", ".psd1"}, nil, []string{"pwsh", "powershell"})
	previewPerl = newPreviewLanguage("Perl", perlRules(),
		[]string{".pl", ".pm"}, []string{"cpanfile"}, []string{"perl"})
	previewAWK = newPreviewLanguage("AWK", awkRules(),
		[]string{".awk"}, nil, []string{"awk", "gawk", "mawk", "nawk"})
	previewDotenv = newPreviewLanguage("Dotenv", dotenvRules(),
		nil, nil, nil)
	previewBatch = newPreviewLanguageWithTokenizer("Batch", editor.TokenizerFunc(tokenizeBatch),
		[]string{".bat", ".cmd"}, nil, nil)
)

func newPreviewLanguage(name string, rules editor.LexerRules, exts, filenames, interps []string) *editor.Language {
	tok, err := editor.NewLexer(rules)
	if err != nil {
		// The rules are package constants; a failure here is a programming
		// error caught by the tests. Without a tokenizer the file still shows
		// as readable text, just uncoloured.
		return nil
	}
	return newPreviewLanguageWithTokenizer(name, tok, exts, filenames, interps)
}

func newPreviewLanguageWithTokenizer(name string, tok editor.Tokenizer, exts, filenames, interps []string) *editor.Language {
	return &editor.Language{
		Name:         name,
		Extensions:   exts,
		Filenames:    filenames,
		Interpreters: interps,
		TabSize:      4,
		Tokenizer:    tok,
	}
}

func addPreviewWords(dst map[string]editor.TokenKind, kind editor.TokenKind, words string) {
	for _, w := range strings.Fields(words) {
		dst[w] = kind
	}
}

// --- PowerShell ---------------------------------------------------------

func powerShellRules() editor.LexerRules {
	words := map[string]editor.TokenKind{}
	addPreviewWords(words, editor.TokenKeyword, `
		begin break catch class clean continue data define do dynamicparam else
		elseif end enum exit filter finally for foreach from function hidden if
		in param process return static switch throw trap try until using var
		while workflow parallel sequence inlinescript configuration module
		requires default validate`)
	addPreviewWords(words, editor.TokenConstant, `true false null`)
	addPreviewWords(words, editor.TokenType, `
		string int long bool boolean byte char decimal double float single uint
		ulong ushort object void array hashtable psobject pscustomobject datetime
		timespan guid scriptblock regex xml xmlattribute xmlnode xmlnodelist
		xmldocument securestring semver`)
	// Comparison and logical operators are spelled as words after a dash.
	addPreviewWords(words, editor.TokenKeyword, `
		eq ne gt lt ge le like notlike match notmatch contains notcontains
		notin replace split join and or not xor is isnot as shl shr band bor
		bxor bnot`)
	return editor.LexerRules{
		LineComments:  []string{"#"},
		BlockComments: [][2]string{{"<#", "#>"}},
		Strings: []editor.StringRule{
			// Here-strings come before the ordinary quotes they start with.
			{Open: "@'", Close: "'@", Multiline: true},
			{Open: `@"`, Close: `"@`, Multiline: true, Variables: true},
			{Open: `"`, Close: `"`, Escape: 0x60 /* ` */, Variables: true},
			{Open: `'`, Close: `'`},
		},
		Words:        words,
		FoldCase:     true,
		IdentChars:   "-",
		CapitalTypes: true, // cmdlets such as Get-ChildItem
		Calls:        true,
		Variables:    true, // $name and ${name}
		Operators:    "=+-*/%<>!&|^~?:@",
	}
}

// --- Perl ---------------------------------------------------------------

func perlRules() editor.LexerRules {
	words := map[string]editor.TokenKind{}
	addPreviewWords(words, editor.TokenKeyword, `
		my our local state sub use no package require do if elsif else unless
		while until for foreach continue last next redo return given when
		default break goto eval die warn print printf say open close binmode
		read write seek tell select sort grep map join split push pop shift
		unshift splice keys values each exists delete defined ref bless scalar
		wantarray caller exit tie untie tied chomp chop chr ord lc uc lcfirst
		ucfirst length substr index rindex sprintf hex oct abs int rand srand
		time sleep eq ne lt gt le ge cmp and or not xor x BEGIN END INIT CHECK
		UNITCHECK DESTROY AUTOLOAD`)
	addPreviewWords(words, editor.TokenConstant, `undef __FILE__ __LINE__ __PACKAGE__ __SUB__`)
	return editor.LexerRules{
		LineComments: []string{"#"},
		Strings: []editor.StringRule{
			{Open: `"`, Close: `"`, Escape: '\\', Variables: true},
			{Open: `'`, Close: `'`, Escape: '\\'},
			{Open: "`", Close: "`", Escape: '\\', Variables: true},
		},
		Words:     words,
		Calls:     true,
		Variables: true, // $name and ${name}
		Operators: "=+-*/%<>!&|^~?:.\\",
	}
}

// --- AWK ----------------------------------------------------------------

func awkRules() editor.LexerRules {
	words := map[string]editor.TokenKind{}
	addPreviewWords(words, editor.TokenKeyword, `
		BEGIN END BEGINFILE ENDFILE break continue delete do else exit for
		function func getline if in next nextfile print printf return while`)
	addPreviewWords(words, editor.TokenConstant, `
		NF NR FNR FS OFS ORS RS FILENAME RSTART RLENGTH SUBSEP CONVFMT OFMT
		ENVIRON ARGC ARGV ARGIND IGNORECASE`)
	addPreviewWords(words, editor.TokenFunction, `
		atan2 cos exp int log rand sin sqrt srand asort asorti gensub gsub
		index length match patsplit split sprintf strftime strtonum sub substr
		tolower toupper system close fflush mktime systime`)
	return editor.LexerRules{
		LineComments: []string{"#"},
		Strings: []editor.StringRule{
			{Open: `"`, Close: `"`, Escape: '\\'},
		},
		Words:     words,
		Calls:     true,
		Operators: "=+-*/%<>!&|^~?:$",
	}
}

// --- dotenv -------------------------------------------------------------

func dotenvRules() editor.LexerRules {
	words := map[string]editor.TokenKind{}
	addPreviewWords(words, editor.TokenConstant, `true false null yes no on off`)
	return editor.LexerRules{
		LineComments: []string{"#"},
		Strings: []editor.StringRule{
			{Open: `"`, Close: `"`, Escape: '\\'},
			{Open: `'`, Close: `'`},
		},
		Words:      words,
		FoldCase:   true,
		AssignKeys: true, // NAME=value: the key is a property
		Variables:  true, // $NAME and ${NAME} in values
		Operators:  "=+:/@-!?.",
	}
}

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

func isBatchWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isBatchWordByte(c byte) bool {
	return isBatchWordStart(c) || (c >= '0' && c <= '9') || c == '-'
}

func isBatchVarByte(c byte) bool {
	return isBatchWordByte(c) || c == '~' || c == '$'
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
// token; emit fills any gap with TokenText before appending the coloured
// range, and the tail is flushed at the end of the line.
func tokenizeBatch(line string, _ uint64, toks []editor.Token) ([]editor.Token, uint64) {
	n := len(line)
	lastEnd := 0
	emit := func(start, end int, kind editor.TokenKind) {
		if start < lastEnd {
			start = lastEnd
		}
		if end <= start {
			return
		}
		if start > lastEnd {
			toks = append(toks, editor.Token{End: start, Kind: editor.TokenText})
		}
		toks = append(toks, editor.Token{End: end, Kind: kind})
		lastEnd = end
	}
	finish := func() ([]editor.Token, uint64) {
		if lastEnd < n {
			toks = append(toks, editor.Token{End: n, Kind: editor.TokenText})
		}
		return toks, 0
	}

	labelStart := 0
	for labelStart < n && (line[labelStart] == ' ' || line[labelStart] == '\t') {
		labelStart++
	}
	if labelStart < n && line[labelStart] == ':' && !(labelStart+1 < n && line[labelStart+1] == ':') {
		// A label line, such as :build; leading indentation stays plain text.
		emit(0, labelStart, editor.TokenText)
		emit(labelStart, n, editor.TokenProperty)
		return toks, 0
	}

	isOp := func(c byte) bool { return strings.IndexByte("=+-*/%<>|&^!", c) >= 0 }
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
			emit(i, n, editor.TokenComment)
			return toks, 0
		case c == '"':
			j := i + 1
			for j < n && line[j] != '"' {
				j++
			}
			if j < n {
				j++
			}
			emit(i, j, editor.TokenString)
			i = j
			atCmdStart = false
		case c == '%' || c == '!':
			if j := batchVariableEnd(line, i); j > i {
				emit(i, j, editor.TokenVariable)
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
			word := strings.ToLower(line[i:j])
			if word == "rem" && atCmdStart {
				emit(i, n, editor.TokenComment)
				return toks, 0
			}
			if kind, ok := batchWords[word]; ok {
				emit(i, j, kind)
				// else/do introduce another command; every other keyword
				// (including echo and set) is followed by arguments.
				atCmdStart = word == "do" || word == "else"
			} else {
				atCmdStart = false
			}
			i = j
		case c >= '0' && c <= '9':
			j := i + 1
			for j < n && line[j] >= '0' && line[j] <= '9' {
				j++
			}
			emit(i, j, editor.TokenNumber)
			i = j
			atCmdStart = false
		case isOp(c):
			j := i + 1
			for j < n && isOp(line[j]) {
				j++
			}
			emit(i, j, editor.TokenOperator)
			if strings.ContainsAny(line[i:j], "&|") {
				atCmdStart = true
			}
			i = j
		case strings.IndexByte("()@,;", c) >= 0:
			emit(i, i+1, editor.TokenPunctuation)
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
	return finish()
}

// --- language resolution ------------------------------------------------

// previewSourceLanguage names the highlight language of a text file shown
// outside Markdown's rendered view. MyGo's own lookup runs first: file name,
// extension, then shebang. Only when it knows nothing does the preview try
// the wider names, extensions and runtimes added here, so built-in
// languages always keep MyGo's exact rules and colours.
func previewSourceLanguage(name, text string) *editor.Language {
	if lang := editor.LanguageForText(name, text); lang != nil {
		return lang
	}
	if lang := previewNamedLanguage(name); lang != nil {
		return lang
	}
	if interp := previewShebangInterpreter(text); interp != "" {
		return previewExtraInterpreter(interp)
	}
	return nil
}

// previewNamedLanguage maps names, extensions and file name patterns that
// MyGo's syntax lookup does not cover onto a language: either one of the
// extra script/config languages of this file or a built-in whose usual
// aliases MyGo leaves out.
func previewNamedLanguage(name string) *editor.Language {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	lower := strings.ToLower(base)
	ext := path.Ext(lower)

	// dotenv files: .env, .env.local, .env.production, service.env.
	if lower == ".env" || strings.HasPrefix(lower, ".env.") || ext == ".env" {
		return previewDotenv
	}
	// Extra extensions of languages MyGo already knows.
	switch ext {
	case ".jsonl", ".ndjson", ".geojson":
		return editor.LanguageNamed("JSON")
	case ".es6":
		return editor.LanguageNamed("JavaScript")
	case ".phtml":
		return editor.LanguageNamed("PHP")
	case ".ru":
		return editor.LanguageNamed("Ruby")
	}
	// Common shell startup files beyond the ones ui/syntax lists, and
	// Perl's dependency file.
	switch lower {
	case ".bash_aliases", ".bash_logout", ".zshenv", ".zprofile", ".zlogin", ".zlogout", ".kshrc", ".mkshrc", ".ashrc":
		return editor.LanguageNamed("Shell")
	case "cpanfile":
		return previewPerl
	}
	// Dockerfiles and Makefiles with suffixes, such as Dockerfile.dev or
	// Makefile.include, while the built-in exact names still come first.
	if strings.HasPrefix(lower, "dockerfile.") || strings.HasPrefix(lower, "dockerfile-") ||
		strings.HasPrefix(lower, "containerfile.") || strings.HasPrefix(lower, "containerfile-") {
		return editor.LanguageNamed("Dockerfile")
	}
	if strings.HasPrefix(lower, "makefile.") || strings.HasPrefix(lower, "gnumakefile.") ||
		strings.HasPrefix(lower, "bsdmakefile.") {
		return editor.LanguageNamed("Makefile")
	}
	// Languages added by the preview.
	switch ext {
	case ".ps1", ".psm1", ".psd1":
		return previewPowerShell
	case ".pl", ".pm":
		return previewPerl
	case ".awk":
		return previewAWK
	case ".bat", ".cmd":
		return previewBatch
	}
	return nil
}

// previewExtraInterpreter maps shebang runtimes that run one of the added
// languages, or a built-in MyGo does not associate with the runtime.
func previewExtraInterpreter(interp string) *editor.Language {
	switch strings.ToLower(interp) {
	case "pwsh", "powershell":
		return previewPowerShell
	case "perl":
		return previewPerl
	case "awk", "gawk", "mawk", "nawk":
		return previewAWK
	case "bun":
		// Bun runs both JavaScript and TypeScript; JavaScript is the base.
		return editor.LanguageNamed("JavaScript")
	}
	return nil
}

// previewShebangInterpreter returns the program named by a script's first
// line, as "bash" for "#!/bin/bash -e" or "perl" for
// "#!/usr/bin/env -S perl -w": the base name without a version suffix.
// It returns "" when the text does not start with a shebang. MyGo's own
// lookup has already seen the runtimes it knows when this is consulted.
func previewShebangInterpreter(text string) string {
	line, ok := strings.CutPrefix(text, "#!")
	if !ok {
		return ""
	}
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(strings.TrimSuffix(line, "\r"))
	if len(fields) == 0 {
		return ""
	}
	name := path.Base(fields[0])
	if name == "env" {
		name = ""
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") || strings.Contains(f, "=") {
				continue
			}
			name = path.Base(f)
			break
		}
	}
	if name == "" {
		return ""
	}
	name = strings.ToLower(name)
	for len(name) > 0 {
		r, size := utf8.DecodeLastRuneInString(name)
		if r < '0' || r > '9' {
			if r == '.' {
				name = name[:len(name)-size]
				continue
			}
			break
		}
		name = name[:len(name)-size]
	}
	return name
}
