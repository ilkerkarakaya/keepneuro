package projectmap

import (
	"slices"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

func usesOf(files map[string]string) []string {
	raw := map[string][]byte{}
	for p, s := range files {
		raw[p] = []byte(s)
	}
	var out []string
	for _, u := range CodeUses(raw) {
		out = append(out, u.From+" -> "+u.To+" "+u.Name)
	}
	return out
}

func check(t *testing.T, got []string, want ...string) {
	t.Helper()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestGoUsesFollowTypes(t *testing.T) {
	check(t, usesOf(map[string]string{
		"go.mod": "module example.com/app // comment\n",
		"store/store.go": `package store
import "database/sql"
type Store struct{ DB *sql.DB }
func (s *Store) Close() error { return nil }
func Open() *Store { return &Store{} }
func Name() string { return "" }`,
		"log/log.go": `package log
type Log struct{}
func (l Log) Close() error { return nil }`,
		"cmd/main.go": `package main
import (
	"fmt"
	db "example.com/app/store"
	"github.com/none/missing"
)
func main() {
	s := db.Open()
	defer s.Close()
	Name := "shadowed"
	fmt.Println(Name, missing.X(), helper())
}`,
		"cmd/help.go":            "package main\nfunc helper() int { return platform() }",
		"cmd/platform_linux.go":  "package main\nfunc platform() int { return 1 }",
		"cmd/platform_darwin.go": "package main\nfunc platform() int { return 2 }",
		"cmd/main_test.go":       "package main\nimport \"testing\"\nfunc TestX(t *testing.T) { helper() }",
		"cmd/out_test.go":        "package main_test\nimport \"example.com/app/store\"\nvar _ = store.Open",
		"tools/gen.go":           "//go:build ignore\npackage main\nfunc main() { broken( }",
	}),
		"cmd/main.go -> store/store.go Open", "cmd/main.go -> store/store.go Close", // not log.Close
		"cmd/main.go -> cmd/help.go helper",
		"cmd/help.go -> cmd/platform_linux.go platform", "cmd/help.go -> cmd/platform_darwin.go platform",
		"cmd/main_test.go -> cmd/help.go helper", "cmd/out_test.go -> store/store.go Open")
}

func TestImportsOfOtherLanguages(t *testing.T) {
	check(t, usesOf(map[string]string{
		"app/__init__.py":  "",
		"app/core.py":      "from . import util\nfrom .db.conn import (\n    connect,  # note\n    close as c,\n)\nimport json, app.util\n\"\"\"\nimport app.fake\n\"\"\"\n",
		"app/util.py":      "import abc\n",
		"app/abc.py":       "",
		"app/fake.py":      "",
		"app/db/conn.py":   "from app import util\nfrom ..util import x\n",
		"src/lib/tool.py":  "",
		"scripts/run.py":   "",
		"tests/test_a.py":  "from lib import tool\n",
		"scripts/local.py": "import run\n",
	}),
		"app/core.py -> app/util.py util", "app/core.py -> app/util.py app.util",
		"app/core.py -> app/db/conn.py connect", "app/core.py -> app/db/conn.py close",
		"app/db/conn.py -> app/util.py util", "app/db/conn.py -> app/util.py x",
		"tests/test_a.py -> src/lib/tool.py tool", "scripts/local.py -> scripts/run.py run")
	check(t, usesOf(map[string]string{
		"tsconfig.json": "{ // comment\n \"compilerOptions\": {\"paths\": {\"@/*\": [\"./src/*\"],},}}",
		"src/main.ts":   "import React, { useState } from 'react'\nimport def, { a as b, type T } from './util.js'\nimport { c } from '@/lib'\nimport './side'\n// import x from './off'\nconst y = await import(\"./lazy\")\nexport * from './util'\n",
		"src/util.ts":   "", "src/lib/index.tsx": "", "src/side.js": "const u = require('./lazy')", "src/lazy.mjs": "", "src/off.ts": "",
	}),
		"src/main.ts -> src/util.ts def", "src/main.ts -> src/util.ts a", "src/main.ts -> src/util.ts T", "src/main.ts -> src/util.ts util",
		"src/main.ts -> src/lib/index.tsx c", "src/main.ts -> src/side.js side", "src/main.ts -> src/lazy.mjs lazy", "src/side.js -> src/lazy.mjs lazy")
	check(t, usesOf(map[string]string{
		"src/main.c": "#include <stdio.h>\n#include \"led.h\"\n/* #include \"off.h\" */\n#include \"drv/pwm.h\"\n", "src/led.h": "", "inc/drv/pwm.h": "", "src/off.h": "",
		"a/com/x/Main.java": "import com.x.util.Str;\nimport static com.x.Conf.LIMIT;\nimport java.util.List;", "a/com/x/util/Str.java": "", "a/com/x/Conf.kt": "",
	}),
		"src/main.c -> src/led.h led.h", "src/main.c -> inc/drv/pwm.h pwm.h", "a/com/x/Main.java -> a/com/x/util/Str.java Str", "a/com/x/Main.java -> a/com/x/Conf.kt Conf")
}

func TestPartNames(t *testing.T) {
	for name, want := range map[string]bool{"LM5164": true, "LM5164DDAR": true, "SMBJ51A": true, "AL8862SP-13": true, "PyroGuard": true, "STM32G030": true,
		"R1012": false, "GPIO12": false, "SOT-23": false, "SHA256": false, "RS485": false, "C1001-C1010": false, "V2": false, "LM51": false, "JavaScript": false} {
		text := "x " + name + ", y"
		found := ""
		if m := partNames(text); len(m) == 1 {
			found = text[m[0][0]:m[0][1]]
		}
		if got := found == name && extract.IsPartName(name); got != want {
			t.Errorf("%s: found %q, name=%v, want %v", name, found, got, want)
		}
	}
	for _, text := range []string{"myLM5164x", "path/LM5164", "_LM5164", "LM5164_v2"} {
		if m := partNames(text); len(m) != 0 {
			t.Errorf("%q: %v", text, m)
		}
	}
}
