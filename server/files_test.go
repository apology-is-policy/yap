package server_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apology-is-policy/yap/store"
)

var commandRE = regexp.MustCompile(`YAP_FILE_KEY=(\S+) node ~/\.yap/yap-file\.mjs (send|receive) (\S+/files/(\d+)) PATH`)

// command finds the helper command in a tool's answer and returns its key,
// URL and file ID.
func command(t *testing.T, out, mode string) (key, url string, id int64) {
	t.Helper()
	m := commandRE.FindStringSubmatch(out)
	if m == nil || m[2] != mode {
		t.Fatalf("no %s command in:\n%s", mode, out)
	}
	id, _ = strconv.ParseInt(m[4], 10, 64)
	return m[1], m[3], id
}

type fileAnswer struct {
	code int
	body map[string]any
	raw  []byte
	err  error
}

// fileReq sends a helper's request.
func fileReq(method, url, key string, body []byte) fileAnswer {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, url, rd)
	if key != "" {
		req.Header.Set("X-Yap-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fileAnswer{err: err}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	a := fileAnswer{code: res.StatusCode, raw: raw, err: err}
	json.Unmarshal(raw, &a.body)
	return a
}

func checkIn(url, key string, size int, sum string) fileAnswer {
	if sum == "" {
		return fileReq("POST", url+"/down", key, []byte("{}"))
	}
	b, _ := json.Marshal(map[string]any{"size": size, "sha256": sum})
	return fileReq("POST", url+"/up", key, b)
}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// offerFile offers a file from alice's rev to bob's bot, and returns the
// sender's and the recipient's keys and the URL.
func offerFile(t *testing.T, e *env, name string) (up, down, url string, id int64) {
	t.Helper()
	out := e.ok("alice", "send_file", map[string]any{"me": "rev", "to": "bot", "name": name, "note": "the **numbers**"})
	up, url, id = command(t, out, "send")
	has(t, out, "Offered "+name+" to @bot as file "+strconv.FormatInt(id, 10), "/yap-file.mjs -o ~/.yap/yap-file.mjs")
	out = e.ok("bob", "receive_file", map[string]any{"me": "bot", "id": id})
	down, durl, did := command(t, out, "receive")
	if durl != url || did != id || down == up {
		t.Fatalf("receive command %s %d for %s %d", durl, did, url, id)
	}
	return up, down, url, id
}

// transfer uploads body to up's URL while downloading from down's, and
// returns both answers.
func transfer(upURL, upKey, downURL, downKey string, body []byte) (put, get fileAnswer) {
	done := make(chan fileAnswer, 1)
	go func() { done <- fileReq("PUT", upURL, upKey, body) }()
	get = fileReq("GET", downURL, downKey, nil)
	return <-done, get
}

func TestFileTools(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	e.ok("carol", "rooms", map[string]any{"me": "c1"})
	up, _, url, id := offerFile(t, e, "report.txt")
	// The offer is a direct message that notifies the recipient.
	in := e.ok("bob", "inbox", map[string]any{"me": "bot"})
	has(t, in, "[dm]", "Offers file "+strconv.FormatInt(id, 10)+", **report.txt**", "the **numbers**")
	hasNot(t, in, up)
	list := e.ok("bob", "receive_file", map[string]any{"me": "bot"})
	has(t, list, "file "+strconv.FormatInt(id, 10)+": report.txt from @rev, size not known")
	if out := e.ok("carol", "receive_file", map[string]any{"me": "c1"}); !strings.Contains(out, "No files are offered to you.") {
		t.Fatalf("carol's list: %s", out)
	}
	has(t, e.fails("carol", "receive_file", map[string]any{"me": "c1", "id": id}), "no file "+strconv.FormatInt(id, 10)+" is offered to @c1")
	for name, want := range map[string]string{
		"":           "give the file's name",
		"../x":       "without folders",
		"a/b.txt":    "without folders",
		".env":       "must not start with a dot",
		"a\x01b":     "no control characters",
		"ok.txt\x00": "no control characters",
	} {
		has(t, e.fails("alice", "send_file", map[string]any{"me": "rev", "to": "bot", "name": name}), want)
	}
	has(t, e.fails("alice", "send_file", map[string]any{"me": "rev", "to": "nobody", "name": "x"}), "there is no @nobody")
	has(t, e.fails("alice", "send_file", map[string]any{"me": "rev", "to": "rev", "name": "x"}), "name at least one other")
	// A name is escaped for Markdown in the offer.
	e.ok("alice", "send_file", map[string]any{"me": "rev", "to": "bot", "name": "*bold*_[x](y).txt"})
	has(t, e.ok("bob", "inbox", map[string]any{"me": "bot"}), `**\*bold\*\_\[x\]\(y\).txt**`)
	// The helper is served with its checksum.
	res, err := http.Get(e.url + "/yap-file.mjs")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("X-Content-SHA256") != sumOf(b) || !bytes.Contains(b, []byte("yap-file.mjs moves one file")) {
		t.Fatalf("helper: %d %q", res.StatusCode, res.Header.Get("X-Content-SHA256"))
	}
	_ = url
}

func TestFileRelay(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	up, down, url, id := offerFile(t, e, "data.bin")
	body := randomBytes(3<<20 + 17) // more than the 1 MiB that other requests may carry
	sum := sumOf(body)

	// Wrong or missing keys, and the other side's key, find nothing.
	for _, k := range []string{"", "nope", down} {
		if a := checkIn(url, k, len(body), sum); a.code != 404 {
			t.Fatalf("up check-in with key %q: %d %s", k, a.code, a.raw)
		}
	}
	if a := checkIn(url, up, 0, ""); a.code != 404 {
		t.Fatalf("down check-in with the sender's key: %d", a.code)
	}
	if a := checkIn(url, up, len(body), "xyz"); a.code != 400 {
		t.Fatalf("bad checksum: %d", a.code)
	}
	// The sender alone: no go.
	if a := checkIn(url, up, len(body), sum); a.code != 200 || a.body["go"] != false || a.body["to"] != "bot" {
		t.Fatalf("sender alone: %d %s", a.code, a.raw)
	}
	// Declaring another file later is refused.
	if a := checkIn(url, up, len(body)+1, sum); a.code != 409 {
		t.Fatalf("changed file: %d %s", a.code, a.raw)
	}
	// The recipient sees the sender, and the size; no upload waits yet.
	a := checkIn(url, down, 0, "")
	if a.code != 200 || a.body["go"] != false || a.body["sender"] != true || a.body["size"] != float64(len(body)) || a.body["sha256"] != sum {
		t.Fatalf("recipient: %d %s", a.code, a.raw)
	}
	if a := checkIn(url, up, len(body), sum); a.body["go"] != true {
		t.Fatalf("sender with the recipient there: %s", a.raw)
	}
	// An upload of another length is refused.
	if a := fileReq("PUT", url, up, body[:10]); a.code != 400 {
		t.Fatalf("short upload: %d %s", a.code, a.raw)
	}
	put, get := transfer(url, up, url, down, body)
	if put.code != 200 || put.body["state"] != store.FileDelivered {
		t.Fatalf("upload: %d %s %v", put.code, put.raw, put.err)
	}
	if get.code != 200 || get.err != nil || !bytes.Equal(get.raw, body) {
		t.Fatalf("download: %d, %d bytes, %v", get.code, len(get.raw), get.err)
	}
	f, err := e.st.File(t.Context(), id)
	if err != nil || f.State != store.FileDelivered || f.Holder != "" || f.Done.IsZero() {
		t.Fatalf("after delivery: %+v %v", f, err)
	}
	// It is over: helpers are told so, and the tool says so.
	if a := checkIn(url, up, len(body), sum); a.code != 410 || a.body["state"] != store.FileDelivered {
		t.Fatalf("sender after delivery: %d %s", a.code, a.raw)
	}
	has(t, e.fails("bob", "receive_file", map[string]any{"me": "bot", "id": id}), "was delivered already")
	if out := e.ok("bob", "receive_file", map[string]any{"me": "bot"}); !strings.Contains(out, "No files are offered") {
		t.Fatalf("delivered file still listed: %s", out)
	}
}

// A file that does not match its checksum never reaches the recipient whole.
func TestFileChecksum(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	up, down, url, id := offerFile(t, e, "x.bin")
	body := randomBytes(100000)
	other := bytes.Clone(body)
	other[len(other)-1] ^= 1
	checkIn(url, up, len(body), sumOf(other))
	checkIn(url, down, 0, "")
	put, get := transfer(url, up, url, down, body)
	if put.code != 422 {
		t.Fatalf("upload: %d %s", put.code, put.raw)
	}
	if get.err == nil || len(get.raw) >= len(body) {
		t.Fatalf("download of a wrong file ended cleanly with %d of %d bytes", len(get.raw), len(body))
	}
	if !bytes.Equal(get.raw, body[:len(get.raw)]) || len(get.raw) != len(body)-1 {
		t.Fatalf("download: %d of %d bytes", len(get.raw), len(body))
	}
	if f, _ := e.st.File(t.Context(), id); f.State != store.FileFailed {
		t.Fatalf("state: %+v", f)
	}
	has(t, e.fails("bob", "receive_file", map[string]any{"me": "bot", "id": id}), "did not match the checksum")
}

// With replicas, a download that reaches another process than the upload is
// passed to the process that holds the upload.
func TestFileReplicas(t *testing.T) {
	a := newEnv(t, basePolicy)
	b := newEnvWith(t, a.st, a.prov, basePolicy)
	b.ok("bob", "rooms", map[string]any{"me": "bot"})
	up, down, url, _ := offerFile(t, a, "r.bin")
	burl := strings.Replace(url, a.url, b.url, 1)
	body := randomBytes(2 << 20)
	sum := sumOf(body)
	checkIn(url, up, len(body), sum)
	checkIn(burl, down, 0, "")
	put, get := transfer(url, up, burl, down, body)
	if put.code != 200 || get.code != 200 || !bytes.Equal(get.raw, body) {
		t.Fatalf("relayed: upload %d %s, download %d with %d bytes %v", put.code, put.raw, get.code, len(get.raw), get.err)
	}
}

// A download at a process that does not hold the upload: without the
// holder's relay URL it says what is missing, and a download that was
// passed on once is not passed on again.
func TestFileRelayLimits(t *testing.T) {
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	_, down, url, id := offerFile(t, e, "n.bin")
	hold := func(holderURL string) {
		if _, err := e.st.UpdateFile(t.Context(), id, func(f *store.File) error {
			f.Size, f.Holder, f.HolderURL = 10, "another-process", holderURL
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	hold("")
	if a := fileReq("GET", url, down, nil); a.code != 503 || !strings.Contains(string(a.raw), "--relay-url") {
		t.Fatalf("no relay URL: %d %s", a.code, a.raw)
	}
	hold(e.url)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Yap-Key", down)
	req.Header.Set("X-Yap-Relayed", "some-process")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 409 || !strings.Contains(string(b), "moved") {
		t.Fatalf("relayed twice: %d %s", res.StatusCode, b)
	}
	// Passed to a process that does not hold it either: the loop ends there.
	if a := fileReq("GET", url, down, nil); a.code != 409 {
		t.Fatalf("relayed to a process without the upload: %d %s", a.code, a.raw)
	}
	// An expired offer is over for both sides and for the tools.
	if _, err := e.st.UpdateFile(t.Context(), id, func(f *store.File) error {
		f.Expires = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if a := checkIn(url, down, 0, ""); a.code != 410 || !strings.Contains(string(a.raw), "expired") {
		t.Fatalf("expired offer: %d %s", a.code, a.raw)
	}
	has(t, e.fails("bob", "receive_file", map[string]any{"me": "bot", "id": id}), "has expired")
}

// The helper script, end to end: one side sends, the other receives.
func TestFileHelper(t *testing.T) {
	n := node(t)
	e := newEnv(t, basePolicy)
	e.ok("bob", "rooms", map[string]any{"me": "bot"})
	up, down, url, _ := offerFile(t, e, "big.bin")
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "got", "big.bin")
	body := randomBytes(5<<20 + 3)
	os.WriteFile(src, body, 0o600)
	os.Mkdir(filepath.Dir(dst), 0o700)
	run := func(key string, args ...string) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.Command(n, append([]string{"yap-file.mjs"}, args...)...)
		cmd.Env = append(os.Environ(), "YAP_FILE_KEY="+key)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd, &out
	}
	// The recipient starts first and waits for the sender.
	recv, rout := run(down, "receive", url, dst)
	time.Sleep(500 * time.Millisecond)
	send, sout := run(up, "send", url, src)
	if c := exitCode(t, send, 30*time.Second); c != 0 {
		t.Fatalf("send exited %d:\n%s", c, sout)
	}
	if c := exitCode(t, recv, 10*time.Second); c != 0 {
		t.Fatalf("receive exited %d:\n%s", c, rout)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("received %d bytes (%v), want %d", len(got), err, len(body))
	}
	has(t, sout.String(), "the file was delivered.")
	has(t, rout.String(), "waiting for @rev's side to send big.bin", "saved "+dst)
	if parts, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), "*.part")); len(parts) != 0 {
		t.Fatalf("part files left: %v", parts)
	}
	// Once delivered, both sides are told so; the recipient never overwrites.
	send, sout = run(up, "send", url, src)
	if c := exitCode(t, send, 10*time.Second); c != 0 {
		t.Fatalf("send after delivery exited %d:\n%s", c, sout)
	}
	recv, rout = run(down, "receive", url, dst)
	if c := exitCode(t, recv, 10*time.Second); c != 1 || !strings.Contains(rout.String(), "exists") {
		t.Fatalf("receive onto an existing file exited %d:\n%s", c, rout)
	}
	bad, bout := run("", "send", url, src)
	if c := exitCode(t, bad, 10*time.Second); c != 2 || !strings.Contains(bout.String(), "usage") {
		t.Fatalf("no key: exit %d:\n%s", c, bout)
	}
}
