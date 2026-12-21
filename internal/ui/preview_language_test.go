package ui

import (
	"image"
	"strings"
	"testing"

	mgo "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// TestPreviewSourceLanguageMainstream checks that the requested mainstream
// languages and their usual file names reach a highlighter: JSON (including
// JSON Lines), the POSIX shells, JavaScript and its module variants, Python,
// TypeScript's non-.ts names, and the other common code and config formats.
func TestPreviewSourceLanguageMainstream(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		// JSON and JSON Lines.
		{"data.json", "{\"ok\": true}\n", "JSON"},
		{"data.jsonl", "{\"a\": 1}\n{\"a\": 2}\n", "JSON"},
		{"events.ndjson", "{\"a\": 1}\n", "JSON"},
		{"geo.geojson", "{\"type\": \"FeatureCollection\"}\n", "JSON"},
		{"tsconfig.json", "{\"compilerOptions\": {}}\n", "JSON"},
		{"data.json5", "{a: 1}\n", "JSON"},
		{"data.jsonc", "// c\n{\"a\": 1}\n", "JSON"},
		// Shells and their startup files.
		{"deploy.sh", "#!/bin/sh\necho hi\n", "Shell"},
		{"deploy.bash", "echo hi\n", "Shell"},
		{"deploy.zsh", "echo hi\n", "Shell"},
		{"deploy.ksh", "echo hi\n", "Shell"},
		{"deploy.fish", "echo hi\n", "Shell"},
		{".bashrc", "alias ll='ls -l'\n", "Shell"},
		{".bash_profile", "export PATH=$HOME/bin:$PATH\n", "Shell"},
		{".bash_aliases", "alias gs='git status'\n", "Shell"},
		{".bash_logout", "clear\n", "Shell"},
		{".zshenv", "export PATH=$HOME/bin:$PATH\n", "Shell"},
		{".zshrc", "alias ll='ls -l'\n", "Shell"},
		{".zprofile", "export EDITOR=vim\n", "Shell"},
		{".profile", "export LANG=C.UTF-8\n", "Shell"},
		{".kshrc", "alias ll='ls -l'\n", "Shell"},
		// JavaScript modules and variants, TypeScript variants.
		{"app.js", "const a = 1;\n", "JavaScript"},
		{"app.mjs", "export const a = 1;\n", "JavaScript"},
		{"app.cjs", "module.exports = 1;\n", "JavaScript"},
		{"app.jsx", "export const A = () => <div/>;\n", "JavaScript"},
		{"app.es6", "const a = 1;\n", "JavaScript"},
		{"app.tsx", "type P = { a: string };\n", "TypeScript"},
		{"app.mts", "export const a: number = 1;\n", "TypeScript"},
		{"app.cts", "export const a: number = 1;\n", "TypeScript"},
		// Python.
		{"tool.py", "def f():\n    pass\n", "Python"},
		{"tool.pyw", "print('hi')\n", "Python"},
		{"tool.pyi", "def f() -> None: ...\n", "Python"},
		// Other mainstream languages and configs MyGo carries.
		{"main.go", "package main\n", "Go"},
		{"main.rs", "fn main() {}\n", "Rust"},
		{"main.c", "int main(void) { return 0; }\n", "C"},
		{"main.cpp", "int main() {}\n", "C++"},
		{"Main.java", "class Main {}\n", "Java"},
		{"lib.rb", "def f; end\n", "Ruby"},
		{"config.ru", "run App\n", "Ruby"},
		{"Rakefile", "task :default\n", "Ruby"},
		{"index.php", "<?php echo 'hi';\n", "PHP"},
		{"page.phtml", "<?php echo 'hi'; ?>\n", "PHP"},
		{"app.lua", "local x = 1\n", "Lua"},
		{"config.yaml", "a: 1\n", "YAML"},
		{"config.yml", "a: 1\n", "YAML"},
		{"Cargo.toml", "[package]\nname = \"x\"\n", "TOML"},
		{"app.ini", "[main]\nkey=value\n", "TOML"},
		{"app.conf", "key=value\n", "TOML"},
		{"query.sql", "SELECT 1;\n", "SQL"},
		{"index.html", "<h1>Hi</h1>\n", "HTML"},
		{"style.css", "body { color: red; }\n", "CSS"},
		{"app.scss", "$c: red;\n", "CSS"},
		{"schema.xml", "<a/>\n", "XML"},
		{"Dockerfile", "FROM alpine\n", "Dockerfile"},
		{"Dockerfile.dev", "FROM alpine\n", "Dockerfile"},
		{"Dockerfile-prod", "FROM alpine\n", "Dockerfile"},
		{"Containerfile.test", "FROM alpine\n", "Dockerfile"},
		{"Makefile", "all:\n\techo hi\n", "Makefile"},
		{"Makefile.include", "all:\n\techo hi\n", "Makefile"},
		{"GNUmakefile.local", "all:\n\techo hi\n", "Makefile"},
		{"README", "# Title\n", "Markdown"},
		{"notes.md", "# Title\n", "Markdown"},
	}
	for _, tc := range cases {
		got := ""
		if lang := previewSourceLanguage(tc.name, tc.text); lang != nil {
			got = lang.Name
			if lang.Tokenizer == nil {
				t.Errorf("%s: language %q has no tokenizer", tc.name, got)
			}
		}
		if got != tc.want {
			t.Errorf("previewSourceLanguage(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestPreviewSourceLanguageScripts checks the script and service-config
// formats the preview adds on top of MyGo's languages, plus the config files
// whose names do not follow a plain extension match.
func TestPreviewSourceLanguageScripts(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		// PowerShell and modules.
		{"tool.ps1", "# comment\nGet-ChildItem -Path .\n", "PowerShell"},
		{"module.psm1", "function Get-X { 1 }\n", "PowerShell"},
		{"data.psd1", "@{ ModuleVersion = '1.0' }\n", "PowerShell"},
		{"TOOL.PS1", "Write-Host 'hi'\n", "PowerShell"},
		// Windows batch.
		{"build.bat", "@echo off\n", "Batch"},
		{"build.cmd", "@echo off\n", "Batch"},
		{"BUILD.BAT", "@echo off\n", "Batch"},
		// Perl and its module/dependency names.
		{"report.pl", "use strict;\nmy $x = 1;\n", "Perl"},
		{"module.pm", "package Demo;\n1;\n", "Perl"},
		{"cpanfile", "requires 'Mojolicious';\n", "Perl"},
		// AWK.
		{"summary.awk", "{ print $1 }\n", "AWK"},
		// dotenv files: bare, dot-prefixed variants, suffixed and *.env.
		{".env", "NAME=demo\n", "Dotenv"},
		{".env.local", "NAME=demo\n", "Dotenv"},
		{".env.production", "NAME=demo\n", "Dotenv"},
		{".env.example", "NAME=demo\n", "Dotenv"},
		{"service.env", "NAME=demo\n", "Dotenv"},
		{"APP.ENV", "NAME=demo\n", "Dotenv"},
		{".envrc", "export NAME=demo\n", "Shell"}, // MyGo knows .envrc as Shell
		// Unrecognised plain text keeps its line numbers only.
		{"notes.txt", "plain text\n", ""},
		{"notes.log", "plain text\n", ""},
		{"data.unknownext", "plain text\n", ""},
		{"plain", "plain text\n", ""},
		{".hidden", "plain text\n", ""},
	}
	for _, tc := range cases {
		got := ""
		if lang := previewSourceLanguage(tc.name, tc.text); lang != nil {
			got = lang.Name
			if lang.Tokenizer == nil {
				t.Errorf("%s: language %q has no tokenizer", tc.name, got)
			}
		}
		if got != tc.want {
			t.Errorf("previewSourceLanguage(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestPreviewSourceLanguageShebangs checks runtime detection for scripts
// without a telling extension: runtimes MyGo already knows and the ones the
// preview maps itself. env options and variable assignments before the
// runtime, version suffixes and CRLF first lines are all understood.
func TestPreviewSourceLanguageShebangs(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"deploy", "#!/usr/bin/env bash\necho hi\n", "Shell"},
		{"deploy-sh", "#!/bin/sh -e\necho hi\n", "Shell"},
		{"deploy-zsh", "#!/usr/bin/env -S zsh -e\necho hi\n", "Shell"},
		{"deploy-fish", "#!/usr/bin/env fish\necho hi\n", "Shell"},
		{"manage", "#!/usr/bin/env python3\nprint(1)\n", "Python"},
		{"manage-versioned", "#!/usr/bin/python3.12 -u\nprint(1)\n", "Python"},
		{"cli", "#!/usr/bin/env node\nconsole.log(1)\n", "JavaScript"},
		{"cli-nodejs", "#!/usr/bin/nodejs\nconsole.log(1)\n", "JavaScript"},
		{"bun-script", "#!/usr/bin/env bun\nconsole.log(1)\n", "JavaScript"},
		{"bun-split", "#!/usr/bin/env -S bun run\nconsole.log(1)\n", "JavaScript"},
		{"bun-env", "#!/usr/bin/env VAR=1 bun\nconsole.log(1)\n", "JavaScript"},
		{"deno-script", "#!/usr/bin/env deno run\nconsole.log(1)\n", "TypeScript"},
		{"nightly", "#!/usr/bin/env -S perl -w\nmy $x = 1;\n", "Perl"},
		{"legacy-perl", "#!/usr/bin/perl5.36 -w\nprint 1;\n", "Perl"},
		{"env-perl", "#!/usr/bin/env VAR=1 perl\nprint 1;\n", "Perl"},
		{"admin", "#!/usr/bin/env pwsh\nWrite-Host 1\n", "PowerShell"},
		{"admin-path", "#!/usr/bin/pwsh -File\nWrite-Host 1\n", "PowerShell"},
		{"win-admin", "#!/usr/bin/powershell -File\nWrite-Host 1\n", "PowerShell"},
		{"extract", "#!/usr/bin/awk -f\n{ print $1 }\n", "AWK"},
		{"gawk-extract", "#!/usr/bin/env -S gawk -f\n{ print $1 }\n", "AWK"},
		{"mawk-extract", "#!/usr/bin/mawk -f\n{ print $1 }\n", "AWK"},
		{"ruby-cli", "#!/usr/bin/env ruby\nputs 1\n", "Ruby"},
		{"lua-cli", "#!/usr/bin/env lua\nprint(1)\n", "Lua"},
		{"php-cli", "#!/usr/bin/env php\n<?php echo 1;\n", "PHP"},
		{"script.txt", "#!/bin/sh\necho hi\n", "Shell"},
		{"bun-crlf", "#!/usr/bin/env bun\r\nconsole.log(1)\r\n", "JavaScript"},
		{"unknown-runtime", "#!/usr/bin/env frobnicate\nhello\n", ""},
		{"not-a-shebang", " #!/bin/bash\necho hi\n", ""},
		{"no-runtime", "#!/usr/bin/env\necho hi\n", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		got := ""
		if lang := previewSourceLanguage(tc.name, tc.text); lang != nil {
			got = lang.Name
		}
		if got != tc.want {
			t.Errorf("previewSourceLanguage(%q, %q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
	}
}

func previewTokenKinds(t *testing.T, name, text string, markdown bool) (string, map[editor.TokenKind]int) {
	t.Helper()
	st := previewSourceState(name, text, markdown)
	lang := st.Buffer.Language()
	if lang == nil || lang.Tokenizer == nil {
		t.Fatalf("%s: no tokenizer (%v)", name, lang)
	}
	kinds := map[editor.TokenKind]int{}
	var state uint64
	for _, line := range strings.Split(text, "\n") {
		var toks []editor.Token
		toks, state = lang.Tokenizer.Tokenize(line, state, toks[:0])
		for _, tok := range toks {
			kinds[tok.Kind]++
		}
	}
	return lang.Name, kinds
}

// TestPreviewSourceLanguageTokenKinds verifies that the mainstream languages
// the user-facing preview promises, and the added script/config languages,
// really produce more than plain text: keywords, strings, comments, numbers,
// functions, variables and the language-specific kinds are all present.
func TestPreviewSourceLanguageTokenKinds(t *testing.T) {
	type sample struct {
		name, text string
		want       []editor.TokenKind
	}
	k := func(names ...string) []editor.TokenKind {
		all := map[string]editor.TokenKind{
			"keyword": editor.TokenKeyword, "type": editor.TokenType, "function": editor.TokenFunction,
			"variable": editor.TokenVariable, "property": editor.TokenProperty, "constant": editor.TokenConstant,
			"number": editor.TokenNumber, "string": editor.TokenString, "comment": editor.TokenComment,
			"operator": editor.TokenOperator, "punctuation": editor.TokenPunctuation,
		}
		out := make([]editor.TokenKind, 0, len(names))
		for _, n := range names {
			out = append(out, all[n])
		}
		return out
	}
	samples := []sample{
		{"data.json", "{\n  \"name\": \"demo\",\n  \"port\": 8080,\n  \"enabled\": true\n}\n", k("property", "string", "number", "constant", "operator", "punctuation")},
		{"deploy.sh", "#!/usr/bin/env bash\nset -euo pipefail\n# deploy\nNAME=\"world\"\nif [ -n \"$NAME\" ]; then\n  echo \"hello $NAME\"\nfi\n", k("keyword", "variable", "string", "comment", "operator")},
		{"app.js", "// greet\nconst name = 'world';\nfunction greet(who) {\n  return 'hello ' + who;\n}\nconsole.log(greet(name));\n", k("keyword", "function", "string", "comment", "operator", "punctuation")},
		{"tool.py", "#!/usr/bin/env python3\n# doc\ndef greet(name: str) -> str:\n    return f'hello {name}'\nif __name__ == '__main__':\n    print(greet('world'))\n", k("keyword", "function", "string", "comment", "operator")},
		{"main.go", "package main\nimport \"fmt\"\n// main\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n", k("keyword", "function", "string", "comment", "punctuation")},
		{"main.rs", "fn main() {\n    // c\n    let x: i32 = 42;\n    println!(\"x = {x}\");\n}\n", k("keyword", "type", "function", "string", "comment", "number")},
		{"tool.ps1", "# comment\nfunction Get-Thing {\n    param([string]$Name = \"world\")\n    Get-ChildItem -Path . | Where-Object { $_.Length -gt 10 }\n}\n", k("keyword", "type", "variable", "string", "comment", "number", "operator")},
		{"build.bat", "@echo off\n:: comment\nset NAME=\"world\"\nif \"%NAME%\"==\"world\" (\n  echo %NAME% !COUNT!\n  goto :done\n)\n:done\nrem finished\n", k("keyword", "variable", "string", "comment", "operator", "property", "punctuation")},
		{"report.pl", "use strict;\n# comment\nmy $name = \"world\";\nmy $len = greet($name);\nsub greet { return length($name) > 0 }\n", k("keyword", "variable", "string", "comment", "number", "operator", "function")},
		{"report.pm", "package Demo;\nuse strict;\n1;\n", k("keyword", "number")},
		{"summary.awk", "BEGIN { FS = \",\" }\n# comment\nNR > 1 { total += length($1); printf \"%s\\n\", $1 }\nEND { print total }\n", k("keyword", "function", "string", "comment", "number", "operator")},
		{".env.local", "# comment\nAPP_NAME=demo\nAPP_PORT=8080\nAPP_DEBUG=true\nDATABASE_URL=\"postgres://user:pass@localhost/app\"\nSINGLE='value'\n", k("property", "string", "comment", "number", "constant", "operator")},
	}
	for _, s := range samples {
		name, kinds := previewTokenKinds(t, s.name, s.text, false)
		for _, want := range s.want {
			if kinds[want] == 0 {
				t.Errorf("%s (%s): tokenizer produced no kind %v; kinds=%v", s.name, name, want, kinds)
			}
		}
	}
}

// TestPreviewMainstreamLanguagesPaint renders every highlighted language in
// the real viewer and compares it with the same text opened as a plain .txt:
// both use the same layout and line numbers, but a highlighted language
// paints its code differently because its tokens take syntax colours. This
// covers the languages most often read in the preview, not only Go.
// Shebang-only files are covered by the language tables instead, since a
// .txt file with a shebang is itself deliberately highlighted.
func TestPreviewMainstreamLanguagesPaint(t *testing.T) {
	samples := []struct{ name, text string }{
		{"data.json", "{\n  \"name\": \"linux-file-look\",\n  \"port\": 8080,\n  \"enabled\": true\n}\n"},
		{"deploy.sh", "# deploy the app\nset -euo pipefail\nNAME=\"world\"\nif [ -n \"$NAME\" ]; then\n  echo \"hello $NAME\"\nfi\n"},
		{"app.js", "// greet\nimport fs from 'node:fs';\nconst name = 'world';\nfunction greet(who) {\n  return 'hello ' + who;\n}\nconsole.log(greet(name));\n"},
		{"app.mjs", "export const answer = 42;\n"},
		{"app.jsx", "export const App = () => <div className=\"app\">Hello</div>;\n"},
		{"tool.py", "# convert rows\ndef greet(name: str) -> str:\n    return f'hello {name}'\nif __name__ == '__main__':\n    print(greet('world'))\n"},
		{"app.tsx", "type Props = { name: string };\nexport const Hello = (p: Props) => <h1>Hello {p.name}</h1>;\n"},
		{"main.go", "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n"},
		{"main.rs", "fn main() {\n    let name = \"world\";\n    println!(\"hello {name}\");\n}\n"},
		{"config.yaml", "name: demo\nports:\n  - 80\n  - 443\nenabled: true\n"},
		{"Cargo.toml", "[package]\nname = \"demo\"\nversion = \"0.1.0\"\n"},
		{"query.sql", "SELECT id, name FROM users WHERE name = 'Ada' ORDER BY id;\n"},
		{"style.css", "body { color: red; font-size: 14px; }\n"},
		{"index.html", "<!doctype html>\n<html><body><h1 class=\"title\">Hello</h1></body></html>\n"},
		{"lib.rb", "def greet(name)\n  puts \"hello #{name}\"\nend\n"},
		{"app.lua", "local function greet(name)\n  return 'hello ' .. name\nend\n"},
		{"init.php", "<?php function greet($name) { return 'hello ' . $name; }\n"},
		{"tool.ps1", "# clean old logs\nparam([string]$Root = \"/var/log/app\")\nfunction Remove-OldLog {\n    param([string]$Path)\n    Get-ChildItem -Path $Path | Where-Object { $_.Length -gt 0 } | Remove-Item -WhatIf\n}\nif (Test-Path $Root) { Remove-OldLog -Path $Root }\n"},
		{"build.bat", "@echo off\nsetlocal enabledelayedexpansion\n:: build the app\nset NAME=world\nif \"%NAME%\"==\"world\" (\n    echo Hello, %NAME%!\n)\nrem done\ngoto :eof\n"},
		{"report.pl", "use strict;\nmy $name = 'world';\nmy @items = (1, 2, 3);\nsub greet { my ($who) = @_; return \"Hello, $who!\"; }\nprint greet($name);\n"},
		{"summary.awk", "BEGIN { FS = \",\" }\n# sum the third column\nNR > 1 { total += $3; printf \"%s: %.2f\\n\", $1, $3 }\nEND { print \"Total:\", total }\n"},
		{".env.local", "# local settings\nAPP_NAME=linux-file-look\nAPP_PORT=8080\nAPP_DEBUG=true\nDATABASE_URL=\"postgres://user:pass@localhost:5432/app\"\n"},
	}
	h := newPreviewHarness(t, 760, 460, nil)
	capture := func(name, text string) (*image.RGBA, mgo.Rect) {
		t.Helper()
		h.v.Preview.Set(previewTextModel(name, text))
		h.tt.Frame()
		field := previewField(t, h.tt)
		if field.Value != text || !field.ReadOnly || !field.Multiline {
			t.Fatalf("%s field = %+v, want the source as read-only multiline text", name, field)
		}
		area, ok := h.tt.Find("文本内容")
		if !ok || area.W <= 0 || area.H <= 0 {
			t.Fatalf("%s editor not found; texts=%q", name, h.tt.Texts())
		}
		frame := h.tt.Image()
		shot := image.NewRGBA(frame.Bounds())
		copy(shot.Pix, frame.Pix)
		return shot, area
	}
	for _, s := range samples {
		lang := previewSourceLanguage(s.name, s.text)
		if lang == nil || lang.Tokenizer == nil {
			t.Errorf("%s: no highlighter language (%v)", s.name, lang)
			continue
		}
		colorShot, colorArea := capture(s.name, s.text)
		plainShot, plainArea := capture("same.txt", s.text)
		if colorArea != plainArea {
			t.Errorf("%s (%s) layout %+v differs from plain text %+v", s.name, lang.Name, colorArea, plainArea)
			continue
		}
		if diff := countDifferentPixels(colorShot.Pix, plainShot, colorArea); diff == 0 {
			t.Errorf("%s (%s) renders pixel-identical to plain text: the highlighter painted nothing", s.name, lang.Name)
		}
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("owned writes: %v", w)
	}
}
