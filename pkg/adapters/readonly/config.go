package readonly

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	openlinker "github.com/OpenLinker-ai/openlinker-go"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/appfiles"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
)

var (
	errConfig     = errors.New("isolated inference is not configured or unavailable")
	errRequest    = errors.New("isolated execution is not authorized")
	errReceipt    = errors.New("read-only input verification failed")
	errModel      = errors.New("isolated inference did not complete")
	modelID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	opaqueID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Config struct {
	Native  NativeConfig
	Fresh   bool
	Files   bool
	Child   bool
	Root    string
	BaseURL string
	Model   string
	KeyFile string
}

func (c Config) Enabled() bool {
	return c.Fresh || c.Child || c.Files
}

func (c Config) Validate() error {
	if runtime.GOOS == "windows" || !c.Enabled() || c.Files && !c.Fresh || !modelID.MatchString(c.Model) ||
		!filepath.IsAbs(c.Root) || filepath.Clean(c.Root) != c.Root || c.Root == filepath.Dir(c.Root) {
		return errConfig
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "/v1" || u.RawPath != "" ||
		c.BaseURL != u.Scheme+"://"+u.Host+"/v1" || strings.ContainsAny(u.Host, "%\\") {
		return errConfig
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || port != strconv.Itoa(n) {
			return errConfig
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return errConfig
	}
	if u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || c.KeyFile != "") {
		return errConfig
	}
	if c.KeyFile != "" && (!filepath.IsAbs(c.KeyFile) || filepath.Clean(c.KeyFile) != c.KeyFile) {
		return errConfig
	}
	return nil
}

type Client struct {
	binding  string
	infer    func(context.Context, completion, int) (string, error)
	config   Config
	channel  string
	key      string
	http     *http.Client
	instance []byte
	rootInfo os.FileInfo
}

func Open(ctx context.Context, cfg Config, channel string) (*Client, error) {
	if ctx.Err() != nil {
		return nil, errConfig
	}
	binding, err := NativeBinding(cfg, channel)
	if err != nil {
		return nil, errConfig
	}
	c, err := openStore(ctx, cfg, channel)
	if err != nil {
		return nil, err
	}
	c.binding = binding
	sweepFolders()
	trial, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := c.probeNative(trial); err != nil {
		return nil, errConfig
	}
	c.infer = c.nativeTurn
	return c, nil
}

func openStore(ctx context.Context, cfg Config, channel string) (*Client, error) {
	if cfg.Validate() != nil || channel != "node_readonly_v1" && channel != "plugin_readonly_v1" || ctx.Err() != nil {
		return nil, errConfig
	}
	c := &Client{
		config: cfg, channel: channel,
		http: &http.Client{
			Transport:     &http.Transport{DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10, TLSHandshakeTimeout: 10 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       120 * time.Second,
		},
	}
	if cfg.KeyFile != "" {
		key, err := appfiles.ReadPrivateSecret(cfg.KeyFile)
		if err != nil || len(key) > 8192 || strings.ContainsAny(key, " \r\n\t") {
			return nil, errConfig
		}
		c.key = key
	}
	if !c.prepareRoot() {
		return nil, errConfig
	}
	return c, nil
}

func (c *Client) exchange(ctx context.Context, method, route string, body []byte, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.config.BaseURL+route, bytes.NewReader(body))
	if err != nil || ctx.Err() != nil {
		return nil, errModel
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		if c.config.Native.Provider == "claude" {
			req.Header.Set("X-Api-Key", c.key)
		} else {
			req.Header.Set("Authorization", "Bearer "+c.key)
		}
	}
	if c.config.Native.Provider == "claude" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	var written atomic.Bool
	if method == http.MethodPost {
		req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { written.Store(true) }}))
	}
	response, err := c.http.Do(req)
	if err != nil {
		if written.Load() {
			return nil, openlinker.ErrRuntimeStopUnconfirmed
		}
		return nil, errModel
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		if method == http.MethodPost {
			return nil, openlinker.ErrRuntimeStopUnconfirmed
		}
		return nil, errModel
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || media != "application/json" || ctx.Err() != nil || !wirejson.Valid(raw) {
		return nil, errModel
	}
	return raw, nil
}

func (c *Client) prepareRoot() bool {
	parent := filepath.Dir(c.config.Root)
	if real, err := filepath.EvalSymlinks(parent); err != nil || real != parent {
		return false
	}
	if err := os.Mkdir(c.config.Root, 0700); err != nil && !os.IsExist(err) {
		return false
	}
	info, err := os.Lstat(c.config.Root)
	if err != nil || !privateDir(info) {
		return false
	}
	c.rootInfo = info
	root, err := c.openRoot()
	if err != nil {
		return false
	}
	defer root.Close()
	existing, err := root.Open(".")
	if err != nil {
		return false
	}
	defer existing.Close()
	entries, err := existing.Readdirnames(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	for _, name := range entries {
		if name != ".instance" && name != "receipts" {
			return false
		}
	}
	const seed = ".instance"
	if len(entries) == 0 {
		token := make([]byte, 32)
		rand.Read(token)
		if writeExclusive(root, seed, token) != nil || existing.Sync() != nil {
			return false
		}
	}
	info, err = root.Lstat(seed)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !providersession.OwnedByCurrentUser(info) || info.Size() != 32 {
		return false
	}
	c.instance, err = root.ReadFile(seed)
	if err != nil || len(c.instance) != 32 {
		return false
	}
	if c.config.Files {
		if err = root.Mkdir("receipts", 0700); err != nil && !os.IsExist(err) {
			return false
		}
		receipts, err := openReceipts(root)
		if err != nil {
			return false
		}
		defer receipts.Close()
		probe := ".probe-" + rand.Text()
		if writeExclusive(receipts, probe, nil) != nil || receipts.Remove(probe) != nil || syncDirectory(receipts) != nil || existing.Sync() != nil || prune(receipts) != nil {
			return false
		}
	}
	return true
}

func privateDir(info os.FileInfo) bool {
	return info.IsDir() && info.Mode().Perm() == 0700 && providersession.OwnedByCurrentUser(info)
}

func (c *Client) openRoot() (*os.Root, error) {
	info, err := os.Lstat(c.config.Root)
	if err != nil || !privateDir(info) || !os.SameFile(c.rootInfo, info) {
		return nil, errConfig
	}
	root, err := os.OpenRoot(c.config.Root)
	if err != nil {
		return nil, errConfig
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errConfig
	}
	return root, nil
}

func writeExclusive(root *os.Root, name string, body []byte) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errReceipt
	}
	defer file.Close()
	if _, err = file.Write(body); err != nil || file.Sync() != nil {
		return errReceipt
	}
	return file.Close()
}

func syncDirectory(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return errReceipt
	}
	defer dir.Close()
	return dir.Sync()
}

func digest(raw []byte) string {
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func (c *Client) fingerprint(fields ...string) string {
	data, _ := json.Marshal(fields)
	mac := hmac.New(sha256.New, c.instance)
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}
