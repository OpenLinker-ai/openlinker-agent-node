package readonly

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	openlinker "github.com/OpenLinker-ai/openlinker-go"
)

type receipt struct {
	Attempt  string    `json:"attempt_sha256"`
	Session  string    `json:"session_sha256"`
	Turn     string    `json:"turn_sha256"`
	Segments []segment `json:"segments"`
}

type segment struct {
	Index  int       `json:"index"`
	Input  string    `json:"input_sha256"`
	Offset int64     `json:"offset"`
	Length int64     `json:"length"`
	SHA256 string    `json:"sha256"`
	At     time.Time `json:"received_at"`
}

func openReceipts(root *os.Root) (*os.Root, error) {
	info, err := root.Lstat("receipts")
	if err != nil || !privateDir(info) {
		return nil, errReceipt
	}
	r, err := root.OpenRoot("receipts")
	if err != nil {
		return nil, errReceipt
	}
	if opened, err := r.Stat("."); err != nil || !os.SameFile(info, opened) {
		r.Close()
		return nil, errReceipt
	}
	return r, nil
}

func prune(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return errReceipt
	}
	defer dir.Close()
	cutoff := time.Now().Add(-24 * time.Hour)
	for {
		entries, err := dir.ReadDir(128)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errReceipt
		}
		for _, entry := range entries {
			name := entry.Name()
			if !(strings.HasSuffix(name, ".json") && digestPattern.MatchString(strings.TrimSuffix(name, ".json"))) && !strings.HasPrefix(name, ".update-") && !strings.HasPrefix(name, ".probe-") {
				continue
			}
			info, err := root.Lstat(name)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
				return errReceipt
			}
			if info.ModTime().Before(cutoff) {
				if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
					return errReceipt
				}
			}
		}
	}
}

func validInputs(items []openlinker.RuntimeReadOnlyInput) bool {
	if len(items) < 2 || len(items) > 4 {
		return false
	}
	seen := map[string]bool{}
	var total int64
	for i, item := range items {
		if item.Index != i || !opaqueID.MatchString(item.InputRef) || seen[item.InputRef] || !digestPattern.MatchString(item.SHA256) || item.SizeBytes < 1 {
			return false
		}
		seen[item.InputRef] = true
		if i == 0 {
			if item.MediaType != "text/plain" || item.SizeBytes > 4*4000 {
				return false
			}
		} else {
			if item.MediaType != "text/plain" && item.MediaType != "image/png" || item.SizeBytes > (10<<20)-total {
				return false
			}
			total += item.SizeBytes
		}
	}
	return true
}

func (c *Client) receiveInputs(ctx context.Context, root *os.Root, r Request, session string) ([]part, error) {
	evidence, err := openReceipts(root)
	if err != nil {
		return nil, errReceipt
	}
	defer evidence.Close()
	work := ".attempt-" + rand.Text()
	if evidence.Mkdir(work, 0700) != nil {
		return nil, errReceipt
	}
	defer evidence.Remove(work)
	dir, err := evidence.OpenRoot(work)
	if err != nil {
		return nil, errReceipt
	}
	defer dir.Close()
	file, err := dir.OpenFile("data", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, errReceipt
	}
	defer file.Close()
	if dir.Remove("data") != nil {
		return nil, errReceipt
	}
	id := c.fingerprint("run", r.Attempt.AgentID, r.Attempt.RunID)
	entry := receipt{
		Attempt: c.fingerprint("attempt", id, r.Attempt.AttemptID),
		Session: session, Turn: c.fingerprint("turn", session, r.Session.TurnRef),
	}
	name := id + ".json"
	raw, err := json.Marshal(entry)
	if err != nil || writeExclusive(evidence, name, raw) != nil || syncDirectory(evidence) != nil {
		return nil, errReceipt
	}
	inputs := r.Session.Inputs
	var pieces []part
	var offset int64
	rejected := false
	receive := func(segmentCtx context.Context, item openlinker.RuntimeReadOnlyInput, from int64, value []byte) error {
		index := len(pieces)
		if rejected || ctx.Err() != nil || segmentCtx.Err() != nil || index >= len(inputs) || item != inputs[index] ||
			from != offset || int64(len(value)) != min(1<<20, item.SizeBytes-offset) {
			rejected = true
			return errReceipt
		}
		rejected = true
		if _, err := file.WriteAt(value, offset); err != nil || file.Sync() != nil {
			return errReceipt
		}
		offset += int64(len(value))
		if offset == item.SizeBytes {
			body := make([]byte, item.SizeBytes)
			if _, err := file.ReadAt(body, 0); err != nil || digest(body) != item.SHA256 {
				return errReceipt
			}
			piece, ok := materialPart(item, body)
			if !ok || file.Truncate(0) != nil {
				return errReceipt
			}
			pieces = append(pieces, piece)
			offset = 0
		}
		entry.Segments = append(entry.Segments, segment{
			Index: index, Input: c.fingerprint("input", item.InputRef), Offset: from, Length: int64(len(value)), SHA256: digest(value), At: time.Now().UTC(),
		})
		raw, err := json.Marshal(entry)
		temp := ".update-" + rand.Text()
		if err != nil || writeExclusive(evidence, temp, raw) != nil {
			return errReceipt
		}
		if evidence.Rename(temp, name) != nil {
			evidence.Remove(temp)
			return errReceipt
		}
		if syncDirectory(evidence) != nil || ctx.Err() != nil || segmentCtx.Err() != nil {
			return errReceipt
		}
		rejected = false
		return nil
	}
	if ctx.Err() != nil || r.Receive(ctx, receive) != nil || rejected || ctx.Err() != nil || len(pieces) != len(inputs) || offset != 0 {
		return nil, errReceipt
	}
	return pieces, nil
}

func materialPart(item openlinker.RuntimeReadOnlyInput, body []byte) (part, bool) {
	if item.MediaType == "text/plain" {
		if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 || item.Index == 0 && !validText(string(body)) {
			return part{}, false
		}
		return part{Type: "text", Text: string(body)}, true
	}
	if !staticPNG(body) {
		return part{}, false
	}
	return part{Type: "image_url", Image: &imageURL{URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(body)}}, true
}

func staticPNG(body []byte) bool {
	cfg, err := png.DecodeConfig(bytes.NewReader(body))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 16_000_000/cfg.Height {
		return false
	}
	for pos := 8; pos < len(body); {
		if len(body)-pos < 12 {
			return false
		}
		size := int64(binary.BigEndian.Uint32(body[pos:]))
		if size > int64(len(body)-pos-12) {
			return false
		}
		switch string(body[pos+4 : pos+8]) {
		case "IHDR", "PLTE", "tRNS", "IDAT":
		case "IEND":
			if pos+12 != len(body) || size != 0 {
				return false
			}
			_, err := png.Decode(bytes.NewReader(body))
			return err == nil
		default:
			return false
		}
		pos += 12 + int(size)
	}
	return false
}
