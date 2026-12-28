package agentsandbox

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	maxLinkHops         = 64
	maxInterpreterDepth = 8
	maxRuntimeFiles     = 1024
	maxManifestBytes    = 1 << 20
	maxScriptLine       = 4096
	modulesDirectory    = "node_modules"
)

type Runtime struct {
	Path    string
	Program string
	Links   map[string]string
	Files   []string
	Trees   []string
	Search  []string

	manifests []string
}

type resolver struct {
	search []string
	found  *Runtime
}

func Resolve(command, searchPath string) (*Runtime, error) {
	r := &resolver{search: filepath.SplitList(searchPath), found: &Runtime{Links: map[string]string{}}}
	path, _, err := r.locate(command)
	if err != nil {
		return nil, err
	}
	r.found.Path = path
	if r.found.Program, err = r.program(path, 0); err != nil {
		return nil, err
	}
	slices.Sort(r.found.Files)
	return r.found, nil
}

func systemRoots() []string {
	roots := []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin", "/usr/lib", "/usr/libexec", "/usr/share", "/nix/store"}
	if runtime.GOOS == "darwin" {
		return append(roots, "/System/Library")
	}
	return append(roots, "/lib", "/lib32", "/lib64", "/usr/lib32", "/usr/lib64", "/etc/alternatives", "/run/current-system/sw")
}

func SystemDirectories() []string { return append(systemRoots(), readableSystem...) }

func inside(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func provided(path string) bool {
	return slices.ContainsFunc(systemRoots(), func(root string) bool { return inside(root, path) })
}

func (r *resolver) locate(command string) (path, directory string, err error) {
	if filepath.IsAbs(command) {
		return filepath.Clean(command), "", nil
	}
	if command == "" || strings.ContainsAny(command, `/\`) {
		return "", "", errors.New("a program must be a name in PATH or an absolute path")
	}
	for _, directory := range r.search {
		if !filepath.IsAbs(directory) {
			continue
		}
		candidate := filepath.Join(directory, command)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, filepath.Clean(directory), nil
		}
	}
	return "", "", fmt.Errorf("%s is not installed or not in PATH", command)
}

func (r *resolver) trace(path string) (string, error) {
	pending := strings.Split(strings.TrimPrefix(filepath.Clean(path), "/"), "/")
	resolved := "/"
	for hops := 0; len(pending) > 0; {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, name)
		info, err := os.Lstat(candidate)
		if err != nil {
			return "", fmt.Errorf("%s does not exist", path)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = candidate
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("%s has too many symbolic links", path)
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", fmt.Errorf("%s cannot be resolved", path)
		}
		if !provided(candidate) {
			r.found.Links[candidate] = target
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		pending = append(strings.Split(strings.TrimPrefix(target, "/"), "/"), pending...)
	}
	return resolved, nil
}

func (r *resolver) covered(path string) bool {
	return provided(path) || slices.Contains(r.found.Files, path) || slices.ContainsFunc(r.found.Trees, func(tree string) bool { return inside(tree, path) })
}

func (r *resolver) add(path string) (bool, error) {
	if r.covered(path) {
		return false, nil
	}
	if len(r.found.Files) >= maxRuntimeFiles {
		return false, errors.New("the agent program depends on too many files")
	}
	r.found.Files = append(r.found.Files, path)
	return true, nil
}

func (r *resolver) program(path string, depth int) (string, error) {
	if depth > maxInterpreterDepth {
		return "", errors.New("the agent program has too many nested interpreters")
	}
	real, err := r.trace(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable program", path)
	}
	if err := r.addPackage(real); err != nil {
		return "", err
	}
	if _, err := r.add(real); err != nil {
		return "", err
	}
	file, err := os.Open(real)
	if err != nil {
		return "", fmt.Errorf("%s cannot be read", path)
	}
	defer file.Close()
	line, err := bufio.NewReaderSize(file, maxScriptLine).ReadSlice('\n')
	if len(line) > 2 && string(line[:2]) == "#!" || string(line) == "#!" {
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("%s has an unreadable first line", path)
		}
		return real, r.interpreter(path, strings.Fields(string(line[2:])), depth)
	}
	if provided(real) {
		return real, nil
	}
	return real, r.libraries(real, real, nil)
}

func (r *resolver) interpreter(script string, words []string, depth int) error {
	if len(words) == 0 || !filepath.IsAbs(words[0]) {
		return fmt.Errorf("%s names no interpreter", script)
	}
	if filepath.Base(words[0]) != "env" {
		_, err := r.program(words[0], depth+1)
		return err
	}
	for _, word := range words[1:] {
		if word = strings.TrimPrefix(word, "-S"); word == "" || strings.HasPrefix(word, "-") || strings.Contains(word, "=") {
			continue
		}
		path, directory, err := r.locate(word)
		if err != nil {
			return fmt.Errorf("%s needs %s: %w", script, word, err)
		}
		if directory != "" && !provided(directory) && !slices.Contains(r.found.Search, directory) {
			r.found.Search = append(r.found.Search, directory)
		}
		_, err = r.program(path, depth+1)
		return err
	}
	return fmt.Errorf("%s names no interpreter", script)
}

func (r *resolver) addPackage(program string) error {
	directory, rest, installed := cutLast(program, "/"+modulesDirectory+"/")
	if !installed || provided(program) {
		return nil
	}
	parts := strings.Split(rest, "/")
	name := parts[0]
	if strings.HasPrefix(name, "@") && len(parts) > 2 {
		name = filepath.Join(parts[0], parts[1])
	}
	root := filepath.Join(directory, modulesDirectory, name)
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return nil
	}
	manifest := filepath.Join(root, "package.json")
	r.found.manifests = append(r.found.manifests, manifest)
	if shared := sharedModules(root, manifest); shared != "" {
		root = shared
		r.found.manifests = append(r.found.manifests, filepath.Join(shared, ".package-lock.json"))
	}
	if !slices.Contains(r.found.Trees, root) {
		r.found.Trees = append(r.found.Trees, root)
	}
	return nil
}

func cutLast(text, separator string) (string, string, bool) {
	index := strings.LastIndex(text, separator)
	if index < 0 {
		return text, "", false
	}
	return text[:index], text[index+len(separator):], true
}

func sharedModules(root, manifest string) string {
	file, err := os.Open(manifest)
	if err != nil {
		return ""
	}
	defer file.Close()
	var declared struct {
		Dependencies map[string]any `json:"dependencies"`
		Optional     map[string]any `json:"optionalDependencies"`
	}
	if json.NewDecoder(io.LimitReader(file, maxManifestBytes)).Decode(&declared) != nil {
		return ""
	}
	names := append(slices.Collect(maps.Keys(declared.Dependencies)), slices.Collect(maps.Keys(declared.Optional))...)
	shared := slices.ContainsFunc(names, func(name string) bool {
		name = filepath.FromSlash(name)
		if exists(filepath.Join(root, modulesDirectory, name)) {
			return false
		}
		for directory := filepath.Dir(root); directory != filepath.Dir(directory); directory = filepath.Dir(directory) {
			if filepath.Base(directory) == modulesDirectory && exists(filepath.Join(directory, name)) {
				return true
			}
		}
		return false
	})
	if !shared {
		return ""
	}
	index := strings.Index(root+"/", "/"+modulesDirectory+"/")
	return root[:index] + "/" + modulesDirectory
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (r *Runtime) CheckPrivate(home string, private []string) error {
	if home != "" && slices.ContainsFunc(r.Trees, func(tree string) bool { return inside(tree, home) }) {
		return errors.New("the agent program is installed so that it would expose the whole home directory; install it as a package or in its own directory")
	}
	for _, blocked := range private {
		if blocked == "" {
			continue
		}
		if slices.ContainsFunc(r.Trees, func(tree string) bool { return inside(tree, blocked) || inside(blocked, tree) }) ||
			slices.ContainsFunc(r.Files, func(file string) bool { return inside(blocked, file) }) {
			return errors.New("the agent program is installed next to logins or session files; install it somewhere else")
		}
	}
	return nil
}

func (r *Runtime) Fingerprint() (string, error) {
	digest := sha256.New()
	files := append([]string{r.Program}, r.Files...)
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return "", errors.New("the agent program is no longer available")
		}
		_, _ = fmt.Fprintf(digest, "%q %d %d %s\n", path, info.Size(), info.ModTime().UnixNano(), inode(info))
	}
	for _, path := range r.manifests {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("the agent package manifest is not a readable file")
		}
		file, err := os.Open(path)
		if err != nil {
			return "", errors.New("the agent package manifest cannot be opened")
		}
		_, _ = fmt.Fprintf(digest, "%q %d %d %s\n", path, info.Size(), info.ModTime().UnixNano(), inode(info))
		_, err = io.CopyN(digest, file, info.Size())
		if closeErr := file.Close(); err != nil || closeErr != nil {
			return "", errors.New("the agent package manifest cannot be read")
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
