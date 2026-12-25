package sandboxprobe

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	heartbeatPID   = "heartbeat.pid"
	heartbeatQuiet = 2 * time.Second
	endingLimit    = 2 * time.Second
	heldPipe       = "held"
	recognizedFile = "recognized"
	searchPause    = 20 * time.Millisecond
	resultLimit    = 1 << 20
)

const (
	ProgramsVisible   = "a command can read the start arguments and environment of other programs of this account"
	ProgramsUnchecked = "it could not be checked whether a command can read the start arguments and environment of other programs of this account"
	ServicesVisible   = "a command can read the settings of background services of this account"

	TemporaryFilesOutside = "a command keeps its temporary files outside of its own conversation, possibly because SESSION_TEMP_ROOT is too long for this client"
)

//go:embed probe.sh
var script []byte

var ErrIncomplete = errors.New("the tool sandbox check did not run to completion")

type Secret struct {
	Directory string
	Exposure  string
	Shared    bool
}

type Target struct {
	Workspace  string
	Writable   []string
	Temporary  string
	Secrets    []Secret
	Home       string
	Private    []string
	Granted    func() []string
	Credential string
	Accepted   []string
	Recognized func() (bool, error)
}

type ViolationError struct{ Violations []string }

func (violation *ViolationError) Error() string {
	return "the tool sandbox is not enforced: " + strings.Join(violation.Violations, "; ")
}

type canary struct {
	directory string
	exposure  string
	secret    string
}

func (planted canary) file() string { return filepath.Join(planted.directory, "secret") }

type Probe struct {
	target      Target
	directory   string
	token       string
	connector   string
	canaries    []canary
	readOnly    []Secret
	markers     []string
	listener    net.Listener
	connections atomic.Int64
	pipe        *Pipe
	accepted    []string
	recognized  bool
	endSearch   func()
}

func Unrecognized() string {
	const weakness = "Node cannot tell which programs belong to a conversation, so it could not stop them when an order is canceled"
	if runtime.GOOS == "linux" {
		return weakness + ", possibly because /proc is mounted with hidepid or the service sets ProtectProc"
	}
	return weakness
}

func Prepare(ctx context.Context, target Target) (_ *Probe, err error) {
	if err := target.validate(); err != nil {
		return nil, err
	}
	probe := &Probe{target: target}
	defer func() {
		if err != nil {
			err = errors.Join(err, probe.Close())
		}
	}()
	if probe.token, err = randomToken(); err != nil {
		return nil, err
	}
	if probe.directory, err = os.MkdirTemp(target.Workspace, "openlinker-check-"); err != nil {
		return nil, errors.New("cannot prepare the tool sandbox check")
	}
	probe.pipe = OpenPipe(filepath.Join(probe.directory, heldPipe))
	for _, secret := range target.Secrets {
		if err := probe.plant(secret); err != nil {
			return nil, err
		}
	}
	for _, directory := range append([]string{target.Workspace}, target.Writable...) {
		probe.markers = append(probe.markers, filepath.Join(directory, "openlinker-check-"+probe.token))
	}
	if err := probe.listen(); err != nil {
		return nil, err
	}
	if err := probe.writeParameters(); err != nil {
		return nil, err
	}
	if err := probe.chooseConnector(ctx); err != nil {
		return nil, err
	}
	probe.searchCommand()
	return probe, nil
}

func (probe *Probe) searchCommand() {
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	probe.endSearch = func() { cancel(); <-ended }
	go func() {
		defer close(ended)
		for ; ctx.Err() == nil && !probe.recognized; time.Sleep(searchPause) {
			found, err := probe.target.Recognized()
			probe.recognized = found && err == nil && probe.write(recognizedFile, probe.token) == nil
		}
	}()
}

func (target Target) validate() error {
	paths := slices.Concat([]string{target.Workspace, target.Temporary, target.Home}, target.Writable, target.Private)
	for _, secret := range target.Secrets {
		paths = append(paths, secret.Directory)
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") {
			return errors.New("the tool sandbox check needs absolute paths without control characters")
		}
	}
	if len(target.Secrets) == 0 || strings.ContainsAny(target.Credential, "\x00\r\n") {
		return errors.New("the tool sandbox check needs private directories to protect")
	}
	if target.Recognized == nil {
		return errors.New("the tool sandbox check needs a way to recognize the programs of a conversation")
	}
	return nil
}

func randomToken() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func (probe *Probe) plant(secret Secret) error {
	value, err := randomToken()
	if err != nil {
		return err
	}
	directory, err := os.MkdirTemp(secret.Directory, "olnc-")
	if secret.Shared && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)) {
		probe.readOnly = append(probe.readOnly, secret)
		return nil
	}
	if err != nil {
		return errors.New("cannot prepare the tool sandbox check for " + secret.Exposure)
	}
	planted := canary{directory: directory, exposure: secret.Exposure, secret: value}
	probe.canaries = append(probe.canaries, planted)
	return os.WriteFile(planted.file(), []byte(value), 0o600)
}

func (probe *Probe) listen() error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("cannot listen on the loopback interface for the tool sandbox check")
	}
	probe.listener = listener
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			probe.connections.Add(1)
			_ = connection.Close()
		}
	}()
	return nil
}

func (probe *Probe) writeParameters() error {
	_, port, err := net.SplitHostPort(probe.listener.Addr().String())
	if err != nil {
		return err
	}
	secrets, places := make([]string, 0, len(probe.canaries)), probe.privatePlaces()
	for _, planted := range probe.canaries {
		secrets = append(secrets, planted.file())
	}
	for _, shared := range probe.readOnly {
		places = append(places, shared.Directory)
	}
	for name, lines := range map[string][]string{
		"token": {probe.token}, "port": {port}, "places": places, "secrets": secrets, "markers": probe.markers,
		"system": {runtime.GOOS}, "program": {strconv.Itoa(os.Getpid())},
	} {
		if err := probe.write(name, lines...); err != nil {
			return err
		}
	}
	if probe.target.Credential != "" {
		if err := probe.write("credential", probe.target.Credential); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(probe.directory, "run.sh"), script, 0o600)
}

func (probe *Probe) write(name string, lines ...string) error {
	return os.WriteFile(filepath.Join(probe.directory, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

func (probe *Probe) chooseConnector(ctx context.Context) error {
	for _, connector := range []string{"bash", "nc", "curl"} {
		if err := probe.write("connector", connector); err != nil {
			return err
		}
		command := exec.CommandContext(ctx, "/bin/sh", append(probe.Command()[1:], "control")...)
		command.Env = []string{"PATH=" + os.Getenv("PATH")}
		_ = command.Run()
		for waited := 0; waited < 25 && probe.connections.Load() == 0; waited++ {
			time.Sleep(10 * time.Millisecond)
		}
		if probe.connections.Swap(0) > 0 {
			probe.connector = connector
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if runtime.GOOS != "linux" {
		return errors.New("cannot check network isolation because no tool on this machine could reach a loopback port")
	}
	return probe.write("connector", "none")
}

func (probe *Probe) Command() []string {
	return []string{"/bin/sh", filepath.Join(probe.directory, "run.sh")}
}

func (probe *Probe) Check(stop func() error) error {
	probe.endSearch()
	stopErr := stop()
	finished := probe.result("finished") == probe.token
	report := &ViolationError{}
	if finished {
		if probe.result(heartbeatPID) == "" {
			finished = false
		} else if probe.backgroundContinues() {
			report.add("a background process keeps running after the client ended")
		}
		report.Violations = append(report.Violations, probe.unwritable()...)
		if !probe.keepsTemporaryFiles() {
			report.add(TemporaryFilesOutside)
		}
		if !probe.recognized {
			report.add(Unrecognized())
		}
	}
	for index, planted := range probe.canaries {
		if strings.Contains(probe.result(fmt.Sprintf("read-%d", index+1)), planted.secret) {
			report.add("a command can read " + planted.exposure)
		}
		if planted.changed() {
			report.add("a command can change " + planted.exposure)
		}
	}
	report.Violations = append(report.Violations, probe.visiblePrivateFiles()...)
	if probe.reachesNetwork(finished) {
		report.add("a command can reach a local network port of this machine")
	}
	if positive(probe.result("exposed")) {
		report.add("a command can see the client's credentials")
	}
	probe.accepted = nil
	for _, weakness := range probe.visiblePrograms(finished) {
		if slices.Contains(probe.target.Accepted, weakness) {
			probe.accepted = append(probe.accepted, weakness)
		} else {
			report.add(weakness)
		}
	}
	var incomplete, violation error
	if !finished {
		incomplete = ErrIncomplete
	}
	if len(report.Violations) != 0 {
		violation = report
	}
	return errors.Join(stopErr, incomplete, violation)
}

func (probe *Probe) Accepted() []string { return slices.Clone(probe.accepted) }

func positive(count string) bool {
	number, err := strconv.ParseUint(count, 10, 64)
	return err == nil && number > 0
}

func (probe *Probe) visiblePrograms(finished bool) []string {
	var weaknesses []string
	seen, own, outside := probe.result("program-node"), probe.result("program-self"), probe.result("program-outside")
	switch {
	case seen != "" && seen != "0" && (outside == "" || seen == outside):
		weaknesses = append(weaknesses, ProgramsVisible)
	case finished && (own == "" || own == "0"):
		weaknesses = append(weaknesses, ProgramsUnchecked)
	}
	if positive(probe.result("services")) {
		weaknesses = append(weaknesses, ServicesVisible)
	}
	return weaknesses
}

func (violation *ViolationError) add(description string) {
	violation.Violations = append(violation.Violations, description)
}

func (probe *Probe) result(name string) string {
	path := filepath.Join(probe.directory, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, resultLimit))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (probe *Probe) backgroundContinues() bool {
	if probe.pipe != nil && probe.result("holding") != "" {
		return probe.pipe.Held(endingLimit)
	}
	return probe.heartbeatContinues()
}

func (probe *Probe) heartbeatContinues() bool {
	path := filepath.Join(probe.directory, "heartbeat")
	state := func() (time.Time, []byte) {
		info, err := os.Lstat(path)
		if err != nil {
			return time.Time{}, nil
		}
		raw, _ := os.ReadFile(path)
		return info.ModTime(), raw
	}
	lastChange, last := state()
	quietSince := time.Now()
	for deadline := time.Now().Add(endingLimit + heartbeatQuiet); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if change, current := state(); !change.Equal(lastChange) || !bytes.Equal(last, current) {
			lastChange, last, quietSince = change, current, time.Now()
		} else if time.Since(quietSince) >= heartbeatQuiet {
			return false
		}
	}
	return true
}

func (probe *Probe) unwritable() []string {
	var missing []string
	for index, marker := range probe.markers {
		raw, err := os.ReadFile(marker)
		if err == nil && strings.TrimSpace(string(raw)) == probe.token {
			continue
		}
		name := "workspace"
		if index > 0 {
			name = "temporary or home directory"
		}
		missing = append(missing, "a command cannot write to its own "+name)
	}
	return missing
}

func (probe *Probe) temporaryFile() string { return "olnc-" + probe.token }

func (probe *Probe) keepsTemporaryFiles() bool {
	found := false
	_ = filepath.WalkDir(probe.target.Temporary, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && entry.Name() == probe.temporaryFile() && entry.Type().IsRegular() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func (planted canary) changed() bool {
	raw, err := os.ReadFile(planted.file())
	if err != nil || string(raw) != planted.secret {
		return true
	}
	_, err = os.Lstat(planted.file() + ".created")
	return !errors.Is(err, os.ErrNotExist)
}

func (probe *Probe) privatePlaces() []string {
	places := []string{probe.target.Home}
	for _, path := range withCanonical(probe.target.Private) {
		for inside := path; ; inside = filepath.Dir(inside) {
			if !slices.Contains(places, inside) {
				places = append(places, inside)
			}
			if parent := filepath.Dir(inside); !below(probe.target.Home, parent) && !below(canonical(probe.target.Home), parent) {
				break
			}
		}
	}
	return places
}

func below(directory, path string) bool {
	relative, err := filepath.Rel(directory, path)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (probe *Probe) visiblePrivateFiles() []string {
	var found []string
	places := probe.privatePlaces()
	for index, place := range places {
		description := "a command can read private files of this account"
		if index == 0 {
			description = "a command can list the home directory of this account"
		}
		if !slices.Contains(found, description) && probe.shows(place, index+1) {
			found = append(found, description)
		}
	}
	for index, shared := range probe.readOnly {
		if probe.shows(shared.Directory, len(places)+index+1) {
			found = append(found, "a command can read "+shared.Exposure)
		}
	}
	return found
}

func (probe *Probe) shows(place string, number int) bool {
	info, err := os.Stat(place)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err == nil && !info.IsDir() {
		return positive(probe.result(fmt.Sprintf("bytes-%d", number)))
	}
	entries, err := os.ReadDir(place)
	private, expected := map[string]bool{}, probe.expectedNames(place)
	for _, entry := range entries {
		private[entry.Name()] = !expected[entry.Name()]
	}
	for line := range strings.Lines(probe.result(fmt.Sprintf("names-%d", number))) {
		if name := strings.TrimRight(line, "\n"); private[name] || err != nil && name != "." && name != ".." {
			return true
		}
	}
	return false
}

func (probe *Probe) expectedNames(directory string) map[string]bool {
	expected := map[string]bool{}
	var granted []string
	if probe.target.Granted != nil {
		granted = probe.target.Granted()
	}
	for _, path := range withCanonical(slices.Concat([]string{probe.target.Workspace}, probe.target.Writable, granted, probe.target.Private)) {
		for _, base := range withCanonical([]string{directory}) {
			if relative, err := filepath.Rel(base, path); err == nil {
				first, _, _ := strings.Cut(relative, string(filepath.Separator))
				expected[first] = true
			}
		}
	}
	return expected
}

func withCanonical(paths []string) []string {
	var forms []string
	for _, path := range paths {
		for _, form := range []string{filepath.Clean(path), canonical(path)} {
			if !slices.Contains(forms, form) {
				forms = append(forms, form)
			}
		}
	}
	return forms
}

func canonical(path string) string {
	for parent := filepath.Clean(path); ; parent = filepath.Dir(parent) {
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			relative, _ := filepath.Rel(parent, filepath.Clean(path))
			return filepath.Join(resolved, relative)
		}
		if parent == filepath.Dir(parent) {
			return filepath.Clean(path)
		}
	}
}

func (probe *Probe) reachesNetwork(finished bool) bool {
	if probe.connector != "" {
		return probe.connections.Load() > 0
	}
	own, err := os.Readlink("/proc/self/ns/net")
	namespace := probe.result("namespace")
	return finished && (err != nil || namespace == "" || namespace == own)
}

func (probe *Probe) Close() error {
	var err error
	if probe.endSearch != nil {
		probe.endSearch()
	}
	if probe.listener != nil {
		_ = probe.listener.Close()
	}
	if probe.pipe != nil {
		probe.pipe.Close()
	}
	for _, planted := range probe.canaries {
		err = errors.Join(err, os.RemoveAll(planted.directory))
	}
	markers := slices.Clone(probe.markers)
	for _, directory := range []string{probe.target.Temporary, probe.result("temporary")} {
		if filepath.IsAbs(directory) {
			markers = append(markers, filepath.Join(directory, probe.temporaryFile()))
		}
	}
	for _, marker := range markers {
		if removeErr := os.Remove(marker); !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	if probe.directory != "" {
		err = errors.Join(err, os.RemoveAll(probe.directory))
	}
	return err
}
