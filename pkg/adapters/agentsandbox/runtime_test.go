package agentsandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type tree struct {
	t    *testing.T
	root string
}

func newTree(t *testing.T) *tree {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &tree{t: t, root: root}
}

func (f *tree) path(name string) string { return filepath.Join(f.root, filepath.FromSlash(name)) }

func (f *tree) write(name, content string) string {
	f.t.Helper()
	path := f.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *tree) link(name, target string) string {
	f.t.Helper()
	path := f.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *tree) node() string {
	f.write("versions/node/bin/node", "#!/bin/sh\nexit 0\n")
	f.link("bin/node", "../versions/node/bin/node")
	return f.path("bin") + string(filepath.ListSeparator) + "/usr/bin" + string(filepath.ListSeparator) + "/bin"
}

func TestAnInstalledPackageExposesOnlyItself(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	search := f.node()
	f.write("lib/node_modules/@vendor/agent/package.json", `{"name":"@vendor/agent","dependencies":{"left":"1"}}`)
	f.write("lib/node_modules/@vendor/agent/node_modules/left/package.json", `{}`)
	program := f.write("lib/node_modules/@vendor/agent/dist/cli.js", "#!/usr/bin/env -S node --no-warnings\n")
	f.write("lib/node_modules/other/package.json", `{}`)
	link := f.link("bin/agent", "../lib/node_modules/@vendor/agent/dist/cli.js")
	for _, command := range []string{"agent", link, program} {
		found, err := Resolve(command, search)
		if err != nil {
			t.Fatal(err)
		}
		if found.Program != program || !reflect.DeepEqual(found.Trees, []string{f.path("lib/node_modules/@vendor/agent")}) {
			t.Fatalf("%s: %+v", command, found)
		}
		if started := map[string]string{"agent": link}[command]; found.Path != command && found.Path != started {
			t.Fatalf("%s would be started as %s", command, found.Path)
		}
		if !slices.Contains(found.Files, f.path("versions/node/bin/node")) || found.Links[f.path("bin/node")] != "../versions/node/bin/node" {
			t.Fatalf("%s: the interpreter is missing: %+v", command, found)
		}
		if !slices.Contains(found.Search, f.path("bin")) {
			t.Fatalf("%s: the interpreter cannot be found again: %v", command, found.Search)
		}
		if command != program && found.Links[link] == "" {
			t.Fatalf("%s: links %v", command, found.Links)
		}
	}
}

func TestHoistedDependenciesNeedTheirSharedDirectory(t *testing.T) {
	t.Parallel()
	for name, manifest := range map[string]string{
		"dependency":          `{"name":"agent","dependencies":{"left":"1"}}`,
		"platform dependency": `{"name":"agent","optionalDependencies":{"absent":"1","left":"1"}}`,
	} {
		f := newTree(t)
		search := f.node()
		f.write("project/node_modules/agent/package.json", manifest)
		program := f.write("project/node_modules/agent/cli.js", "#!/usr/bin/env node\n")
		f.write("project/node_modules/left/package.json", `{}`)
		found, err := Resolve(program, search)
		if err != nil || !reflect.DeepEqual(found.Trees, []string{f.path("project/node_modules")}) {
			t.Fatalf("%s: %+v %v", name, found, err)
		}
	}
	f := newTree(t)
	search := f.node()
	f.write("project/node_modules/agent/package.json", `{"name":"agent","optionalDependencies":{"absent":"1"}}`)
	program := f.write("project/node_modules/agent/cli.js", "#!/usr/bin/env node\n")
	if found, err := Resolve(program, search); err != nil || !reflect.DeepEqual(found.Trees, []string{f.path("project/node_modules/agent")}) {
		t.Fatalf("a package without shared dependencies: %+v %v", found, err)
	}
}

func TestAScriptOutsideAPackageExposesOneFile(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	search := f.node()
	f.write("home/dev/agent/package.json", `{"name":"agent","dependencies":{"left":"1"}}`)
	f.write("home/dev/agent/.env", "SECRET=1")
	program := f.write("home/dev/agent/dist/cli.js", "#!/usr/bin/env node\n")
	found, err := Resolve(program, search)
	if err != nil || len(found.Trees) != 0 || !slices.Contains(found.Files, program) {
		t.Fatalf("%+v %v", found, err)
	}
}

func TestInterpreters(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	search := f.node()
	python := f.write("python/bin/python3.12", "#!/bin/sh\n")
	venv := f.link("tool/bin/python", python)
	for name, test := range map[string]struct {
		line string
		want []string
	}{
		"system shell":      {"#!/bin/sh\n", nil},
		"environment":       {"#!/usr/bin/env node\n", []string{f.path("versions/node/bin/node")}},
		"with a flag":       {"#! /usr/bin/env -S KEY=1 node --flag\n", []string{f.path("versions/node/bin/node")}},
		"absolute":          {"#!" + venv + " -I\n", []string{python}},
		"through the links": {"#!" + f.path("bin/node") + "\n", []string{f.path("versions/node/bin/node")}},
	} {
		program := f.write("scripts/"+strings.ReplaceAll(name, " ", "-"), test.line)
		found, err := Resolve(program, search)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, want := range test.want {
			if !slices.Contains(found.Files, want) {
				t.Errorf("%s: %v does not contain %s", name, found.Files, want)
			}
		}
	}
	for name, line := range map[string]string{"missing": "#!/usr/bin/env no-such-interpreter\n", "empty": "#!\n", "gone": "#!" + f.path("absent") + "\n"} {
		program := f.write("scripts/broken-"+name, line)
		if _, err := Resolve(program, search); err == nil {
			t.Errorf("%s: the script was accepted", name)
		} else if name == "missing" && !strings.Contains(err.Error(), "no-such-interpreter") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUnusableCommandsAreRejected(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	f.link("loop/a", "b")
	f.link("loop/b", "a")
	plain := f.write("plain", "text")
	if err := os.Chmod(plain, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, command := range map[string]string{"loop": f.path("loop/a"), "directory": f.root, "missing": f.path("none"), "not executable": plain, "not in PATH": "openlinker-no-such-agent", "relative": "./agent"} {
		if found, err := Resolve(command, "/usr/bin:/bin"); err == nil {
			t.Errorf("%s: %+v", name, found)
		}
	}
}

func TestNativeProgramsBringTheirLibraries(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native sandboxing supports macOS and Linux")
	}
	own, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	found, err := Resolve(own, "/usr/bin:/bin")
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Trees) != 0 || !slices.Contains(found.Files, found.Program) {
		t.Fatalf("%+v", found)
	}
	for _, path := range found.Files {
		if strings.HasPrefix(path, "/usr/lib/") || strings.HasPrefix(path, "/System/") {
			t.Errorf("system library %s is listed", path)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	found, err = Resolve(node, os.Getenv("PATH"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range found.Files {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s is not a regular file: %v", path, err)
		}
	}
	for link := range found.Links {
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is not a link: %v", link, err)
		}
	}
}

func TestExposureIsCheckedAgainstPrivatePaths(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	home := f.path("home")
	for name, test := range map[string]struct {
		found   Runtime
		allowed bool
	}{
		"package in home":     {Runtime{Trees: []string{f.path("home/.nvm/lib/node_modules/agent")}, Files: []string{f.path("home/.nvm/bin/node")}}, true},
		"home itself":         {Runtime{Trees: []string{home}}, false},
		"above home":          {Runtime{Trees: []string{f.root}}, false},
		"inside private":      {Runtime{Files: []string{f.path("home/.ssh/agent")}}, false},
		"around private":      {Runtime{Trees: []string{f.path("home/data")}}, false},
		"next to private":     {Runtime{Trees: []string{f.path("home/data-tools")}}, true},
		"file in a tree path": {Runtime{Files: []string{f.path("home/agent")}}, true},
	} {
		err := test.found.CheckPrivate(home, []string{f.path("home/.ssh"), f.path("home/data/sessions"), ""})
		if (err == nil) != test.allowed {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFingerprintsFollowEveryFile(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	search := f.node()
	f.write("lib/node_modules/agent/package.json", `{"name":"agent","version":"1.0.0"}`)
	program := f.write("lib/node_modules/agent/cli.js", "#!/usr/bin/env node\n")
	print := func() string {
		t.Helper()
		found, err := Resolve(program, search)
		if err != nil {
			t.Fatal(err)
		}
		value, err := found.Fingerprint()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := print()
	if first != print() {
		t.Fatal("an unchanged installation got another fingerprint")
	}
	for _, change := range []func(){
		func() { f.write("lib/node_modules/agent/package.json", `{"name":"agent","version":"1.0.1"}`) },
		func() { f.write("versions/node/bin/node", "#!/bin/sh\nexit 1 # newer\n") },
		func() { f.write("lib/node_modules/agent/cli.js", "#!/usr/bin/env node\nnewer()\n") },
	} {
		change()
		next := print()
		if next == first {
			t.Fatal("a changed installation kept its fingerprint")
		}
		first = next
	}
}

func TestFingerprintTracksManifestContentsWithUnchangedMetadata(t *testing.T) {
	t.Parallel()
	f := newTree(t)
	search := f.node()
	program := f.write("lib/node_modules/agent/cli.js", "#!/usr/bin/env node\n")
	f.write("lib/node_modules/left/package.json", `{}`)
	pkg := "lib/node_modules/agent/package.json"
	lock := "lib/node_modules/.package-lock.json"
	read := func() string {
		t.Helper()
		resolved, err := Resolve(program, search)
		if err != nil {
			t.Fatal(err)
		}
		value, err := resolved.Fingerprint()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	f.write(pkg, `{"dependencies":{"left":"1"}}`)
	absent := read()
	f.write(lock, `{"version":"1"}`)
	if absent == read() {
		t.Fatal("installing the optional lockfile had no effect")
	}
	for _, name := range []string{pkg, lock} {
		path := f.path(name)
		before := read()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f.write(name, strings.Replace(string(data), "1", "2", 1))
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		after := read()
		if before == after || after != read() {
			t.Fatalf("fingerprint did not track %s contents", name)
		}
	}
	if err := os.Remove(f.path(lock)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.path(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := Resolve(program, search)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolved.Fingerprint(); err == nil {
		t.Fatal("accepted a directory as a lockfile")
	}
}
