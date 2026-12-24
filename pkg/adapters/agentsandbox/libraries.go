package agentsandbox

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	loadDylib         = 0xc
	loadWeakDylib     = 0x80000018
	loadReexportDylib = 0x8000001f
	loadUpwardDylib   = 0x80000023
	loadRunPath       = 0x8000001c
)

type imports struct {
	libraries   []string
	directories []string
	interpreter string
}

func (r *resolver) libraries(program, path string, inherited []string) error {
	needed, ok := readImports(path)
	if !ok {
		return nil
	}
	origin := filepath.Dir(path)
	directories := slices.Clone(inherited)
	for _, directory := range needed.directories {
		directory = strings.NewReplacer("@loader_path", origin, "$ORIGIN", origin, "${ORIGIN}", origin, "@executable_path", filepath.Dir(program)).Replace(directory)
		if filepath.IsAbs(directory) {
			directories = append(directories, filepath.Clean(directory))
		}
	}
	if needed.interpreter != "" {
		needed.libraries = append(needed.libraries, needed.interpreter)
	}
	for _, name := range needed.libraries {
		location := findLibrary(name, origin, filepath.Dir(program), directories)
		if location == "" {
			continue
		}
		real, err := r.trace(location)
		if err != nil {
			continue
		}
		added, err := r.add(real)
		if err != nil {
			return err
		}
		if added {
			if err := r.libraries(program, real, directories); err != nil {
				return err
			}
		}
	}
	return nil
}

func findLibrary(name, origin, executable string, directories []string) string {
	candidates := []string{}
	switch {
	case strings.HasPrefix(name, "@loader_path/"):
		candidates = append(candidates, filepath.Join(origin, strings.TrimPrefix(name, "@loader_path/")))
	case strings.HasPrefix(name, "@executable_path/"):
		candidates = append(candidates, filepath.Join(executable, strings.TrimPrefix(name, "@executable_path/")))
	case filepath.IsAbs(name):
		candidates = append(candidates, filepath.Clean(name))
	default:
		name = strings.TrimPrefix(name, "@rpath/")
		if runtime.GOOS == "linux" {
			directories = append(slices.Clone(directories), "/usr/local/lib", "/usr/local/lib64")
		}
		for _, directory := range directories {
			candidates = append(candidates, filepath.Join(directory, name))
		}
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func readImports(path string) (imports, bool) {
	if file, err := elf.Open(path); err == nil {
		defer file.Close()
		return elfImports(file), true
	}
	if file, err := macho.Open(path); err == nil {
		defer file.Close()
		return machoImports(file), true
	}
	bundle, err := macho.OpenFat(path)
	if err != nil {
		return imports{}, false
	}
	defer bundle.Close()
	wanted := macho.CpuArm64
	if runtime.GOARCH == "amd64" {
		wanted = macho.CpuAmd64
	}
	index := slices.IndexFunc(bundle.Arches, func(architecture macho.FatArch) bool { return architecture.Cpu == wanted })
	return machoImports(bundle.Arches[max(index, 0)].File), true
}

func elfImports(file *elf.File) imports {
	found := imports{}
	found.libraries, _ = file.ImportedLibraries()
	for _, tag := range []elf.DynTag{elf.DT_RPATH, elf.DT_RUNPATH} {
		values, _ := file.DynString(tag)
		for _, value := range values {
			found.directories = append(found.directories, strings.Split(value, ":")...)
		}
	}
	for _, segment := range file.Progs {
		if segment.Type == elf.PT_INTERP && segment.Filesz < maxScriptLine {
			raw := make([]byte, segment.Filesz)
			if _, err := segment.ReadAt(raw, 0); err == nil {
				found.interpreter = string(bytes.TrimRight(raw, "\x00"))
			}
		}
	}
	return found
}

func machoImports(file *macho.File) imports {
	found := imports{}
	for _, load := range file.Loads {
		raw := load.Raw()
		if len(raw) < 12 {
			continue
		}
		kind, start := file.ByteOrder.Uint32(raw), int(file.ByteOrder.Uint32(raw[8:]))
		if start >= len(raw) {
			continue
		}
		text := string(raw[start:])
		if end := strings.IndexByte(text, 0); end >= 0 {
			text = text[:end]
		}
		switch kind {
		case loadDylib, loadWeakDylib, loadReexportDylib, loadUpwardDylib:
			found.libraries = append(found.libraries, text)
		case loadRunPath:
			found.directories = append(found.directories, text)
		}
	}
	return found
}
