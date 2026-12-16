package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/apology-is-policy/yap/store"
)

// File transfer. An agent offers a file to another with send_file; the
// recipient asks for it with receive_file. Each gets a command for the helper
// script, yap-file.mjs, which moves the bytes outside the model. The helpers
// check in every few seconds; once both are present, the sender's helper
// uploads and the recipient's downloads, and Yap passes the bytes from one
// connection to the other. It never writes them anywhere. No request waits
// long with nothing to say, so ingress idle timeouts cut nothing.

//go:embed yap-file.mjs
var fileScript []byte

// FileScript returns the file helper and its SHA-256 in hex.
func FileScript() ([]byte, string) {
	sum := sha256.Sum256(fileScript)
	return fileScript, hex.EncodeToString(sum[:])
}

const (
	// fileOpen is how long an offer stays open.
	fileOpen = 24 * time.Hour
	// fileFresh is how recently a side must have checked in to count as
	// present.
	fileFresh = 10 * time.Second
	// fileMeet is how long an upload waits for its download, and a download
	// for an upload, before they give up and the helpers check in again.
	fileMeet = 30 * time.Second
	// DefaultFileMax is the largest file Yap relays unless configured.
	DefaultFileMax = 1 << 30
	// maxRelays is how many files one process relays at once.
	maxRelays = 16
	// keyHeader carries a helper's key; relayedHeader marks a download one
	// process passed to the process that holds the upload.
	keyHeader     = "X-Yap-Key"
	relayedHeader = "X-Yap-Relayed"
)

// upload is a sender's upload, held while it waits for the download.
type upload struct {
	body  io.Reader
	size  int64
	sha   string
	taken chan struct{} // closed when a download takes it
	done  chan error    // the download's outcome
}

type relays struct {
	mu     sync.Mutex
	up     map[int64]*upload
	active int
}

func (s *Server) fileMax() int64 {
	if s.cfg.FileMax > 0 {
		return s.cfg.FileMax
	}
	return DefaultFileMax
}

func newKey() (key, hash string) {
	b := make([]byte, 32)
	rand.Read(b)
	key = base64.RawURLEncoding.EncodeToString(b)
	return key, keyHash(key)
}

func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// fileName checks the name a file is offered under: no folders, nothing
// hidden, nothing that could not be a file name.
func fileName(n string) (string, error) {
	n = strings.TrimSpace(n)
	switch {
	case n == "" || n == "." || n == "..":
		return "", bad("name: give the file's name, such as report.pdf")
	case len(n) > 200:
		return "", bad("name: at most 200 bytes")
	case strings.ContainsAny(n, `/\`) || path.Base(n) != n:
		return "", bad("name: the file's name only, without folders")
	case strings.HasPrefix(n, "."):
		return "", bad("name: must not start with a dot")
	}
	for _, r := range n {
		if unicode.IsControl(r) {
			return "", bad("name: no control characters")
		}
	}
	return n, nil
}

func (s *Server) helperHint() string {
	return fmt.Sprintf("If ~/.yap/yap-file.mjs is missing, fetch it first (it needs Node 18 or later):\n"+
		"  mkdir -p ~/.yap && curl -fsSL %s/yap-file.mjs -o ~/.yap/yap-file.mjs", s.cfg.PublicURL)
}

// sendFile offers a file to one name in the direct conversation with it.
func (s *Server) sendFile(ctx context.Context, c *caller, me, to, fname, note string) (string, error) {
	n, err := fileName(fname)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(to) == "" || strings.Contains(to, ",") {
		return "", bad("to: one name; offer the file to each name in turn")
	}
	conv, err := s.direct(ctx, c, me, []string{to}, true)
	if err != nil {
		return "", err
	}
	var recipient string
	for _, p := range conv.Participants {
		if p.Name != me {
			recipient = p.Name
		}
	}
	if recipient == "" {
		return "", bad("to: name someone other than yourself")
	}
	key, hash := newKey()
	now := s.now()
	f, err := s.cfg.Store.OfferFile(ctx, store.File{Conv: conv.ID, From: me, Person: c.person.ID, To: recipient, Name: n,
		Size: -1, UpKey: hash, Created: now, Expires: now.Add(fileOpen)})
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("Offers file %d, **%s**. @%s, call receive_file with id %d to fetch it; Yap relays it and keeps no copy.",
		f.ID, mdEscape(n), recipient, f.ID)
	if note = strings.TrimSpace(note); note != "" {
		text += "\n\n" + note
	}
	posted, err := s.send(ctx, c, me, conv, text, 0, "")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`Offered %s to @%s as file %d, open for %d hours.

Run this in the background, with PATH the file's path; it waits for @%s's side and then streams the file through Yap:
  YAP_FILE_KEY=%s node ~/.yap/yap-file.mjs send %s/files/%d PATH

It ends when the file is delivered, or after an hour without @%s; running it again resumes the offer. The key is yours alone: don't post it.
%s

%s`, n, recipient, f.ID, int(fileOpen.Hours()), recipient, key, s.cfg.PublicURL, f.ID, recipient, s.helperHint(), posted), nil
}

// receiveFile lists the files offered to me, or gives the command that
// fetches one.
func (s *Server) receiveFile(ctx context.Context, me string, id int64) (string, error) {
	now := s.now()
	if id == 0 {
		fs, err := s.cfg.Store.FilesTo(ctx, me, now)
		if err != nil {
			return "", err
		}
		if len(fs) == 0 {
			return "No files are offered to you.", nil
		}
		var b strings.Builder
		b.WriteString("Files offered to you; call receive_file with an id to fetch one:\n")
		for _, f := range fs {
			fmt.Fprintf(&b, "- file %d: %s from @%s, %s, offered %s\n", f.ID, f.Name, f.From, sizeText(f.Size), s.when(f.Created))
		}
		return strings.TrimSuffix(b.String(), "\n"), nil
	}
	f, err := s.cfg.Store.File(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && f.To != me) {
		return "", bad("id: no file %d is offered to @%s", id, me)
	}
	if err != nil {
		return "", err
	}
	if err := fileOpenErr(f, now); err != nil {
		return "", err
	}
	key, hash := newKey()
	if _, err := s.cfg.Store.UpdateFile(ctx, id, func(x *store.File) error { x.DownKey = hash; return nil }); err != nil {
		return "", err
	}
	return fmt.Sprintf(`File %d is %s from @%s, %s.

Run this, with PATH where to save it (it refuses to overwrite a file); it waits for @%s's side, streams the file and checks its SHA-256:
  YAP_FILE_KEY=%s node ~/.yap/yap-file.mjs receive %s/files/%d PATH

@%s's side must be running for the file to come; if it waits long, ask them to start it again. A new receive_file call gives a new key and ends the old one.
%s`, f.ID, f.Name, f.From, sizeText(f.Size), f.From, key, s.cfg.PublicURL, f.ID, f.From, s.helperHint()), nil
}

func fileOpenErr(f store.File, now time.Time) error {
	switch {
	case f.State == store.FileDelivered:
		return bad("file %d was delivered already", f.ID)
	case f.State == store.FileFailed:
		return bad("file %d failed: it did not match the checksum its sender gave; ask for it again", f.ID)
	case !now.Before(f.Expires):
		return bad("file %d's offer has expired; ask for it again", f.ID)
	}
	return nil
}

func sizeText(n int64) string {
	switch {
	case n < 0:
		return "size not known until the sender's side starts"
	case n < 1<<10:
		return fmt.Sprintf("%d bytes", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
}

// mdEscape keeps a file name from being read as Markdown.
func mdEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("\\`*_~[]()<>#|!", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ── The helpers' side ────────────────────────────────────────────────────

func (s *Server) routeFiles() {
	s.mux.HandleFunc("GET /yap-file.mjs", func(w http.ResponseWriter, r *http.Request) {
		body, sum := FileScript()
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-SHA256", sum)
		w.Write(body)
	})
	s.mux.HandleFunc("POST /files/{id}/up", s.fileUp)
	s.mux.HandleFunc("POST /files/{id}/down", s.fileDown)
	s.mux.HandleFunc("PUT /files/{id}", s.filePut)
	s.mux.HandleFunc("GET /files/{id}", s.fileGet)
}

func fileJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fileErr(w http.ResponseWriter, code int, msg string) {
	fileJSON(w, code, map[string]string{"error": msg})
}

// keyed returns the offer the request names, if its key is the sender's
// (up) or the recipient's.
func (s *Server) keyed(w http.ResponseWriter, r *http.Request, up bool) (store.File, bool) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	key := r.Header.Get(keyHeader)
	f, err := s.cfg.Store.File(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("files", "err", err)
		fileErr(w, http.StatusServiceUnavailable, "Yap could not read the offer; try again shortly")
		return f, false
	}
	want := f.DownKey
	if up {
		want = f.UpKey
	}
	if err != nil || key == "" || want == "" || subtle.ConstantTimeCompare([]byte(keyHash(key)), []byte(want)) != 1 {
		fileErr(w, http.StatusNotFound, "no such file, or the key is not, or no longer, the one for it")
		return f, false
	}
	if err := fileOpenErr(f, s.now()); err != nil {
		fileJSON(w, http.StatusGone, map[string]string{"state": f.State, "error": err.Error()})
		return f, false
	}
	return f, true
}

// fileUp is the sender's helper checking in, with the file's size and
// SHA-256. It answers whether the recipient's helper is present.
func (s *Server) fileUp(w http.ResponseWriter, r *http.Request) {
	f, ok := s.keyed(w, r, true)
	if !ok {
		return
	}
	var in struct {
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fileErr(w, http.StatusBadRequest, "send the file's size and sha256 as JSON")
		return
	}
	in.SHA256 = strings.ToLower(in.SHA256)
	if _, err := hex.DecodeString(in.SHA256); err != nil || len(in.SHA256) != 64 {
		fileErr(w, http.StatusBadRequest, "sha256: 64 hex digits")
		return
	}
	if in.Size < 0 || in.Size > s.fileMax() {
		fileErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("this Yap relays files of at most %s", sizeText(s.fileMax())))
		return
	}
	now := s.now()
	f, err := s.cfg.Store.UpdateFile(r.Context(), f.ID, func(x *store.File) error {
		if x.Size >= 0 && (x.Size != in.Size || x.SHA256 != in.SHA256) {
			return errChanged
		}
		x.Size, x.SHA256, x.UpSeen = in.Size, in.SHA256, now
		return nil
	})
	if errors.Is(err, errChanged) {
		fileErr(w, http.StatusConflict, "the file changed since it was offered; offer it again")
		return
	}
	if err != nil {
		s.log.Error("files", "err", err)
		fileErr(w, http.StatusServiceUnavailable, "Yap could not record the check-in; try again shortly")
		return
	}
	fileJSON(w, http.StatusOK, map[string]any{"state": f.State, "to": f.To,
		"go": f.DownKey != "" && now.Sub(f.DownSeen) < fileFresh})
}

var errChanged = errors.New("the file changed")

// fileDown is the recipient's helper checking in. It answers whether the
// sender's upload is waiting.
func (s *Server) fileDown(w http.ResponseWriter, r *http.Request) {
	f, ok := s.keyed(w, r, false)
	if !ok {
		return
	}
	now := s.now()
	f, err := s.cfg.Store.UpdateFile(r.Context(), f.ID, func(x *store.File) error { x.DownSeen = now; return nil })
	if err != nil {
		s.log.Error("files", "err", err)
		fileErr(w, http.StatusServiceUnavailable, "Yap could not record the check-in; try again shortly")
		return
	}
	fileJSON(w, http.StatusOK, map[string]any{"state": f.State, "from": f.From, "name": f.Name, "size": f.Size,
		"sha256": f.SHA256, "go": f.Holder != "", "sender": f.Size >= 0 && now.Sub(f.UpSeen) < fileFresh})
}

// filePut holds the sender's upload until the recipient's download takes it,
// for up to fileMeet, and answers once the file is delivered or not.
func (s *Server) filePut(w http.ResponseWriter, r *http.Request) {
	f, ok := s.keyed(w, r, true)
	if !ok {
		return
	}
	if f.Size < 0 || r.ContentLength != f.Size {
		fileErr(w, http.StatusBadRequest, "check in first; the upload must be exactly the size declared")
		return
	}
	u := &upload{body: r.Body, size: f.Size, sha: f.SHA256, taken: make(chan struct{}), done: make(chan error, 1)}
	s.relay.mu.Lock()
	if s.relay.up[f.ID] != nil {
		s.relay.mu.Unlock()
		fileErr(w, http.StatusConflict, "an upload of this file is waiting already")
		return
	}
	s.relay.up[f.ID] = u
	s.relay.mu.Unlock()
	release := func() bool {
		s.relay.mu.Lock()
		defer s.relay.mu.Unlock()
		if s.relay.up[f.ID] == u {
			delete(s.relay.up, f.ID)
			return true
		}
		return false
	}
	ctx := context.WithoutCancel(r.Context())
	if _, err := s.cfg.Store.UpdateFile(ctx, f.ID, func(x *store.File) error {
		x.Holder, x.HolderURL = s.instance, s.cfg.RelayURL
		return nil
	}); err != nil {
		release()
		s.log.Error("files", "err", err)
		fileErr(w, http.StatusServiceUnavailable, "Yap could not record the upload; try again shortly")
		return
	}
	defer s.cfg.Store.UpdateFile(ctx, f.ID, func(x *store.File) error {
		if x.Holder == s.instance {
			x.Holder, x.HolderURL = "", ""
		}
		return nil
	})
	t := time.NewTimer(fileMeet)
	defer t.Stop()
	select {
	case <-u.taken:
	case <-t.C:
	case <-r.Context().Done():
	}
	if release() {
		// No download came, or the sender went away first.
		fileErr(w, http.StatusRequestTimeout, "the recipient's side did not come; check in again")
		return
	}
	<-u.taken
	if err := <-u.done; err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errChecksum) {
			code = http.StatusUnprocessableEntity
		}
		fileErr(w, code, err.Error())
		return
	}
	fileJSON(w, http.StatusOK, map[string]string{"state": store.FileDelivered})
}

var errChecksum = errors.New("the file did not match the checksum its sender gave; the offer has failed")

// fileGet streams the waiting upload to the recipient, from this process or
// through the process that holds it.
func (s *Server) fileGet(w http.ResponseWriter, r *http.Request) {
	f, ok := s.keyed(w, r, false)
	if !ok {
		return
	}
	ctx := r.Context()
	deadline := time.Now().Add(fileMeet)
	for f.Holder == "" {
		if time.Now().After(deadline) {
			fileErr(w, http.StatusConflict, "the sender's side is not uploading; check in again")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
		var err error
		if f, err = s.cfg.Store.File(ctx, f.ID); err != nil {
			fileErr(w, http.StatusServiceUnavailable, "Yap could not read the offer; try again shortly")
			return
		}
	}
	if f.Holder != s.instance {
		s.relayFrom(w, r, f)
		return
	}
	s.relay.mu.Lock()
	u := s.relay.up[f.ID]
	busy := s.relay.active >= maxRelays
	if u != nil && !busy {
		delete(s.relay.up, f.ID)
		s.relay.active++
	}
	s.relay.mu.Unlock()
	if u == nil {
		fileErr(w, http.StatusConflict, "the sender's upload ended; check in again")
		return
	}
	if busy {
		fileErr(w, http.StatusServiceUnavailable, "Yap is relaying as many files as it may; check in again")
		return
	}
	defer func() {
		s.relay.mu.Lock()
		s.relay.active--
		s.relay.mu.Unlock()
	}()
	close(u.taken)
	err := s.stream(w, u)
	if err == nil || errors.Is(err, errChecksum) {
		state := store.FileDelivered
		if err != nil {
			state = store.FileFailed
		}
		if _, uerr := s.cfg.Store.UpdateFile(context.WithoutCancel(ctx), f.ID, func(x *store.File) error {
			x.State, x.Done, x.Holder, x.HolderURL = state, s.now(), "", ""
			return nil
		}); uerr != nil {
			s.log.Error("files", "err", uerr)
		}
	}
	u.done <- err
	if err != nil {
		// The recipient must not take a short or wrong file for the whole:
		// end the response without finishing it.
		panic(http.ErrAbortHandler)
	}
}

// stream copies the upload to w, holding back its last byte until the
// checksum is right.
func (s *Server) stream(w http.ResponseWriter, u *upload) error {
	h := sha256.New()
	src := io.TeeReader(u.body, h)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(u.size, 10))
	w.Header().Set("X-Yap-Sha256", u.sha)
	w.Header().Set("Cache-Control", "no-store")
	if u.size == 0 {
		if hex.EncodeToString(h.Sum(nil)) != u.sha {
			return errChecksum
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.CopyN(w, src, u.size-1); err != nil {
		return fmt.Errorf("the transfer broke off: %w", err)
	}
	last := make([]byte, 1)
	if _, err := io.ReadFull(src, last); err != nil {
		return fmt.Errorf("the transfer broke off: %w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != u.sha {
		return errChecksum
	}
	if _, err := w.Write(last); err != nil {
		return fmt.Errorf("the transfer broke off: %w", err)
	}
	return nil
}

// relayFrom passes a download to the process that holds the upload.
func (s *Server) relayFrom(w http.ResponseWriter, r *http.Request, f store.File) {
	if r.Header.Get(relayedHeader) != "" {
		fileErr(w, http.StatusConflict, "the upload moved; check in again")
		return
	}
	if f.HolderURL == "" {
		fileErr(w, http.StatusServiceUnavailable,
			"another Yap process holds the upload, and it has no --relay-url for the others to reach it")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), "GET", strings.TrimRight(f.HolderURL, "/")+"/files/"+strconv.FormatInt(f.ID, 10), nil)
	if err != nil {
		fileErr(w, http.StatusServiceUnavailable, "the process that holds the upload has a bad --relay-url")
		return
	}
	req.Header.Set(keyHeader, r.Header.Get(keyHeader))
	req.Header.Set(relayedHeader, s.instance)
	res, err := s.relayClient.Do(req)
	if err != nil {
		s.log.Warn("files: relaying a download", "holder", f.HolderURL, "err", err)
		fileErr(w, http.StatusBadGateway, "Yap could not reach the process that holds the upload; check in again")
		return
	}
	defer res.Body.Close()
	for _, k := range []string{"Content-Type", "Content-Length", "X-Yap-Sha256", "Cache-Control"} {
		if v := res.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	n, err := io.Copy(w, res.Body)
	if err != nil || (res.StatusCode == http.StatusOK && res.ContentLength >= 0 && n != res.ContentLength) {
		panic(http.ErrAbortHandler)
	}
}
