package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// frames returns n MP3 frames of 128 kbit/s stereo, each filled with mark.
func frames(n int, mark byte) []byte {
	frame := bytes.Repeat([]byte{mark}, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0x00}) // 44.1 kHz
	return bytes.Repeat(frame, n)
}

func monoFrames(n int, mark byte) []byte {
	b := frames(n, mark)
	for i := 0; i < len(b); i += 417 {
		b[i+3] = 0xc0
	}
	return b
}

func id3(title, artist string) []byte {
	text := func(id, s string) string { return id + string([]byte{0, 0, 0, byte(len(s) + 1), 0, 0, 3}) + s }
	body := text("TIT2", title) + text("TPE1", artist)
	return append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, byte(len(body))}, body...)
}

func TestMP3(t *testing.T) {
	info := frames(1, 0)
	copy(info[36:], "Xing")
	file := slicesConcat(id3("Song", "Band"), info, frames(100, 1), []byte("junk"), frames(100, 2), []byte("TAG"), make([]byte, 125))
	d, err := measureMP3(bytes.NewReader(file))
	if want := 200 * 1152 * time.Second / 44100; err != nil || d.Round(time.Millisecond) != want.Round(time.Millisecond) {
		t.Errorf("duration = %v, %v; want %v", d, err, want)
	}
	if got := readTitle(bytes.NewReader(file)); got != "Band - Song" {
		t.Errorf("title = %q", got)
	}
	for name, data := range map[string][]byte{"empty": nil, "text": bytes.Repeat([]byte("hello "), 5000),
		"ones": bytes.Repeat([]byte{0xff}, 50000), "tag only": []byte("ID3\x03\x00\x00\x7f\x7f\x7f\x7f"), "short": frames(3, 1)} {
		if _, err := measureMP3(bytes.NewReader(data)); err == nil {
			t.Errorf("%s passed as MP3", name)
		}
	}
}

func slicesConcat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func FuzzMP3(f *testing.F) {
	f.Add(slicesConcat(id3("a", "b"), frames(3, 1)))
	f.Fuzz(func(t *testing.T, b []byte) {
		measureMP3(bytes.NewReader(b))
		readTitle(bytes.NewReader(b))
	})
}

func (b *browser) hostStation(name string) {
	b.t.Helper()
	contains(b.t, b.post2("/stations/new", 200, map[string]string{"name": name, "description": "d", "source": "hosted"}, nil), "Broadcast "+name)
}

// post2 sends a multipart form with MP3 files.
func (b *browser) post2(path string, status int, fields map[string]string, tracks map[string][]byte) string {
	b.t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		w.WriteField(k, v)
	}
	for name, data := range tracks {
		f, _ := w.CreateFormFile("tracks", name)
		f.Write(data)
	}
	w.Close()
	req, _ := http.NewRequest("POST", b.base+path, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return b.do(req, status)
}

func (s *site) liveAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.app.live = LiveAddress{Port: ln.Addr().(*net.TCPAddr).Port}
	go s.app.serveLive(ln)
	return ln.Addr().String()
}

// source connects like a broadcasting app and returns the reply's first line.
func source(t *testing.T, addr, request, key string, headers ...string) (net.Conn, string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	auth := base64.StdEncoding.EncodeToString([]byte("source:" + key))
	fmt.Fprintf(conn, "%s\r\nAuthorization: Basic %s\r\n%s\r\n\r\n", request, auth, strings.Join(headers, "\r\n"))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return conn, strings.TrimSpace(line)
}

const mp3Type = "Content-Type: audio/mpeg"

// tuneIn starts listening. The returned function reads until it finds want.
func (s *site) tuneIn(t *testing.T, id int64) func(want []byte) error {
	t.Helper()
	res, err := http.Get(fmt.Sprintf("%s/listen/%d", s.URL, id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("listen: %s %s", res.Status, res.Header.Get("Content-Type"))
	}
	var got []byte
	return func(want []byte) error {
		timer := time.AfterFunc(8*time.Second, func() { res.Body.Close() })
		defer timer.Stop()
		buf := make([]byte, 4096)
		for !bytes.Contains(got, want) {
			n, err := res.Body.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				return err
			}
		}
		return nil
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("still not true: %s", what)
}

func (s *site) key(t *testing.T, id int64) string {
	t.Helper()
	st, err := s.store.station(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return st.StreamKey
}

func TestLiveShow(t *testing.T) {
	s := newSite(t)
	addr := s.liveAddr(t)
	b := s.browser(t)
	b.signup("ama")
	b.hostStation("Sky")
	b.get("/listen/1", 503)
	key := s.key(t, 1)

	if _, line := source(t, addr, "SOURCE /station-1 HTTP/1.0", "wrong", mp3Type); !strings.Contains(line, "401") {
		t.Errorf("wrong password: %q", line)
	}
	if _, line := source(t, addr, "PUT /station-1 HTTP/1.1", key, "Content-Type: application/ogg"); !strings.Contains(line, "403") {
		t.Errorf("Ogg: %q", line)
	}

	first, line := source(t, addr, "SOURCE /station-1 HTTP/1.0", key, mp3Type)
	if !strings.Contains(line, "200") {
		t.Fatalf("SOURCE: %q", line)
	}
	first.Write(frames(20, 1))
	eventually(t, "live", func() bool { return s.app.hub.isLive(1) })
	find := s.tuneIn(t, 1)
	first.Write(frames(20, 2))
	if err := find(frames(1, 2)); err != nil {
		t.Fatalf("listener heard nothing of the show: %v", err)
	}

	source(t, addr, "GET /admin/metadata?mode=updinfo&mount=/station-1&song="+url.QueryEscape("Osibisa - Sunshine Day")+" HTTP/1.0", key)
	guest := s.browser(t)
	contains(t, guest.get("/stations/1", 200), "A live show is on")
	contains(t, guest.post("/stations/1/ping", 200), "Live: Osibisa - Sunshine Day")
	contains(t, b.get("/stations/1/broadcast", 200), "live.</strong> Now on: Osibisa - Sunshine Day")

	// An app that comes back replaces its old connection, and listeners stay on.
	second, line := source(t, addr, "PUT /station-1 HTTP/1.1", key, mp3Type, "Expect: 100-continue")
	if !strings.Contains(line, "100") {
		t.Fatalf("PUT: %q", line)
	}
	second.Write(frames(20, 3))
	if err := find(frames(1, 3)); err != nil {
		t.Fatalf("listener lost at the takeover: %v", err)
	}
	if _, err := io.Copy(io.Discard, first); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the old connection stayed open")
	}

	// A new password throws out whoever uses the old one.
	b.post("/stations/1/key", 200)
	if s.key(t, 1) == key {
		t.Error("password unchanged")
	}
	eventually(t, "off air", func() bool { return !s.app.hub.isLive(1) })
	b.get("/listen/1", 503)
	contains(t, b.get("/dashboard", 200), "is off air")
}

func TestAutoDJ(t *testing.T) {
	s := newSite(t)
	addr := s.liveAddr(t)
	b, other := s.browser(t), s.browser(t)
	b.signup("ama")
	other.signup("kofi")
	b.hostStation("Sky")

	contains(t, b.post2("/stations/1/tracks", 422, nil, map[string][]byte{"notes.mp3": []byte("just text")}), "notes isn&#39;t an MP3 file")
	contains(t, b.post2("/stations/1/tracks", 422, nil, nil), "Choose one or more")
	long := append(id3("One", "Band"), frames(400, 1)...) // 10 seconds
	page := b.post2("/stations/1/tracks", 200, nil, map[string][]byte{"a.mp3": long})
	contains(t, page, "Band - One")
	contains(t, page, "0:10")
	page = b.post2("/stations/1/tracks", 200, nil, map[string][]byte{"second song.mp3": frames(400, 2)})
	contains(t, page, "second song")
	s.app.musicLimit = int64(len(long)) * 2
	contains(t, b.post2("/stations/1/tracks", 422, nil, map[string][]byte{"c.mp3": frames(400, 3)}), "no room left for c")

	other.get("/stations/1/broadcast", 404)
	other.post2("/stations/1/tracks", 404, nil, map[string][]byte{"x.mp3": long})
	other.post("/stations/1/tracks/1/delete", 404)
	other.post("/stations/1/key", 404)

	find := s.tuneIn(t, 1)
	if err := find(frames(30, 1)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "title shown", func() bool { _, title := s.app.hub.nowPlaying(1); return title == "Band - One" })

	// A live show takes over and hands back, all on one connection.
	live, _ := source(t, addr, "SOURCE /station-1 HTTP/1.0", s.key(t, 1), mp3Type)
	live.Write(frames(20, 9))
	if err := find(frames(1, 9)); err != nil {
		t.Fatalf("live show: %v", err)
	}
	live.Close()
	if err := find(frames(1, 2)); err != nil {
		t.Fatalf("Auto DJ didn't come back with the next track: %v", err)
	}

	// Browsers can't follow a change of format, so listeners must reconnect.
	mono, _ := source(t, addr, "SOURCE /station-1 HTTP/1.0", s.key(t, 1), mp3Type)
	mono.Write(monoFrames(20, 8))
	if err := find(monoFrames(1, 8)); err != io.EOF {
		t.Errorf("format change: %v", err)
	}
	mono.Close()

	order := func() string {
		tracks, err := s.store.tracks(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, tr := range tracks {
			titles = append(titles, tr.Title)
		}
		return strings.Join(titles, ", ")
	}
	b.post("/stations/1/tracks/2/up", 200)
	if got := order(); got != "second song, Band - One" {
		t.Errorf("order after moving up: %s", got)
	}
	b.post("/stations/1/shuffle", 200, "shuffle", "1")
	seen := map[int64]bool{}
	for range 4 {
		tr, err := s.app.hub.channel(1).nextTrack(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		seen[tr.ID] = true
	}
	if len(seen) != 2 {
		t.Errorf("shuffle played only %v", seen)
	}
	b.post("/stations/1/tracks/1/delete", 200)
	b.post("/stations/1/tracks/2/delete", 200)
	eventually(t, "off air", func() bool { st, err := s.store.station(t.Context(), 1); return err == nil && st.OffAir() })

	// Moving to another service ends hosting.
	b.saveStation("/stations/1/edit", 200, "Sky", "s1a2b3c4d5e", nil)
	st, err := s.store.station(t.Context(), 1)
	if err != nil || st.Hosted || st.StreamURL != "https://streams.radio.co/s1a2b3c4d5e/listen" {
		t.Errorf("linked station = %+v, %v", st, err)
	}
	b.get("/stations/1/broadcast", 404)
}
