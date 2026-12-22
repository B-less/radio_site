package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type site struct {
	*httptest.Server
	store *Store
	app   *App
}

// newSite runs against SQLite, or against TEST_DATABASE_URL (which it wipes).
func newSite(t *testing.T) *site {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	store, err := openStore(dbURL, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	if dbURL != "" {
		if _, err := store.db.Exec(`TRUNCATE users, sessions, stations, station_images, listeners, plays, tracks, track_pieces RESTART IDENTITY`); err != nil {
			t.Fatal(err)
		}
	}
	app, err := newApp(store, newStreamChecker(false), "Test Radio")
	if err != nil {
		t.Fatal(err)
	}
	app.check = func(context.Context, string) StreamResult { return StreamResult{OK: true, Message: "Works"} }
	t.Cleanup(app.jobs.Wait)
	t.Cleanup(app.hub.close)
	srv := httptest.NewServer(app.routes())
	t.Cleanup(srv.Close)
	return &site{srv, store, app}
}

type browser struct {
	t    *testing.T
	base string
	http.Client
}

func (s *site) browser(t *testing.T) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t, s.URL, http.Client{Jar: jar}}
}

func (b *browser) do(req *http.Request, status int) string {
	b.t.Helper()
	res, err := b.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != status {
		b.t.Fatalf("%s %s = %d, want %d\n%s", req.Method, req.URL.Path, res.StatusCode, status, body)
	}
	return string(body)
}

func (b *browser) get(path string, status int) string {
	b.t.Helper()
	req, _ := http.NewRequest("GET", b.base+path, nil)
	return b.do(req, status)
}

func (b *browser) post(path string, status int, pairs ...string) string {
	b.t.Helper()
	form := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		form.Set(pairs[i], pairs[i+1])
	}
	req, _ := http.NewRequest("POST", b.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req, status)
}

func (b *browser) saveStation(path string, status int, name, stream string, image []byte) string {
	b.t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("name", name)
	w.WriteField("description", "All day long")
	w.WriteField("stream_url", stream)
	w.WriteField("category", "music")
	if image != nil {
		f, _ := w.CreateFormFile("image", "logo")
		f.Write(image)
	}
	w.Close()
	req, _ := http.NewRequest("POST", b.base+path, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return b.do(req, status)
}

func (b *browser) signup(name string) {
	b.t.Helper()
	b.post("/signup", 200, "username", name, "password", "correct horse", "confirm", "correct horse")
}

func contains(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("page is missing %q\n%s", want, body)
	}
}

var png = []byte("\x89PNG\r\n\x1a\n0000")

const stream = "https://example.com/live.mp3"

func TestAccounts(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	contains(t, b.get("/dashboard", 200), "<h1>Log in</h1>")

	contains(t, b.post("/signup", 422, "username", "a", "password", "short", "confirm", "other"), "at least 8 characters")
	b.signup("Ama")
	contains(t, b.get("/dashboard", 200), "You have no stations yet")
	contains(t, s.browser(t).post("/signup", 422, "username", "ama", "password", "correct horse", "confirm", "correct horse"), "taken")

	b.post("/logout", 200)
	contains(t, b.get("/dashboard", 200), "<h1>Log in</h1>")
	contains(t, b.post("/login", 422, "username", "ama", "password", "wrong"), "is wrong")
	contains(t, b.post("/login", 422, "username", "nobody", "password", "wrong"), "is wrong")
	contains(t, b.post("/login", 200, "username", "ama", "password", "correct horse", "next", "/dashboard/profile"), "Member since")

	other := s.browser(t)
	other.post("/login", 200, "username", "ama", "password", "correct horse")
	b.post("/dashboard/profile", 422, "current", "wrong", "password", "new password", "confirm", "new password")
	contains(t, b.post("/dashboard/profile", 200, "current", "correct horse", "password", "new password", "confirm", "new password"), "Password changed")
	contains(t, other.get("/dashboard", 200), "<h1>Log in</h1>")
}

func TestStationLifecycle(t *testing.T) {
	s := newSite(t)
	ama, kofi, guest := s.browser(t), s.browser(t), s.browser(t)
	ama.signup("ama")
	kofi.signup("kofi")

	contains(t, ama.saveStation("/stations/new", 422, "", "javascript:alert(1)", []byte("<html>")), "JPEG, PNG")
	contains(t, ama.saveStation("/stations/new", 422, "Big", stream, append(png, make([]byte, maxImage)...)), "smaller than 5 MB")
	ama.saveStation("/stations/new", 200, "Sky <FM>", stream, png)
	contains(t, guest.get("/stations/1", 200), "Sky &lt;FM&gt;")
	if guest.get("/stations/1/image", 200) != string(png) {
		t.Error("image doesn't match the upload")
	}

	// Only the owner or an admin can change it.
	kofi.get("/stations/1/edit", 404)
	kofi.saveStation("/stations/1/edit", 404, "Stolen", stream, nil)
	kofi.post("/stations/1/delete", 404)
	kofi.get("/admin", 404)
	ama.saveStation("/stations/1/edit", 200, "Sky Two", stream, nil)
	contains(t, guest.get("/", 200), "Sky Two")
	guest.get("/stations/1/image", 200) // kept

	if err := s.store.makeAdmin(t.Context(), "KOFI"); err != nil {
		t.Fatal(err)
	}
	contains(t, kofi.get("/admin", 200), "Sky Two")
	kofi.post("/admin/users/2/delete", 422) // himself
	kofi.post("/stations/1/delete", 200)
	guest.get("/stations/1", 404)
	guest.get("/stations/1/image", 404)
	ama.saveStation("/stations/new", 200, "Again", stream, png)
	kofi.post("/admin/users/1/delete", 200)
	guest.get("/stations/2", 404)
	contains(t, ama.get("/dashboard", 200), "<h1>Log in</h1>")
}

func TestGuestsSeeFiveStations(t *testing.T) {
	s := newSite(t)
	b, guest := s.browser(t), s.browser(t)
	b.signup("ama")
	for _, n := range []string{"One", "Two", "Three", "Four", "Five", "Six"} {
		b.saveStation("/stations/new", 200, n, stream, nil)
	}
	if n := strings.Count(guest.get("/", 200), "<li data-station"); n != 5 {
		t.Errorf("guest sees %d stations", n)
	}
	if n := strings.Count(b.get("/", 200), "<li data-station"); n != 6 {
		t.Errorf("member sees %d stations", n)
	}
}

func TestListening(t *testing.T) {
	s := newSite(t)
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	s.store.now = func() time.Time { return now }
	ama, guest := s.browser(t), s.browser(t)
	ama.signup("ama")
	ama.saveStation("/stations/new", 200, "Sky", stream, nil)

	check := func(listeners, plays int64) {
		t.Helper()
		st, err := s.store.station(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if st.Listeners != listeners || st.Plays != plays {
			t.Errorf("listeners, plays = %d, %d; want %d, %d", st.Listeners, st.Plays, listeners, plays)
		}
	}
	guest.post("/stations/1/ping", 400) // no cookie yet
	guest.get("/stations/1", 200)
	guest.post("/stations/1/ping", 200)
	guest.post("/stations/1/ping", 200)
	check(1, 1)
	ama.post("/stations/1/ping", 200)
	check(2, 2)
	now = now.Add(2 * time.Minute)
	check(0, 2)
	guest.post("/stations/1/ping", 200)
	check(1, 3)
	contains(t, ama.get("/dashboard", 200), "1 person is listening now")
	contains(t, ama.get("/dashboard?days=7&station=1", 200), "1 March: 3 plays")
	now = now.AddDate(0, 0, 30)
	check(0, 0)
	guest.post("/stations/99/ping", 404)
}

func TestCrossSitePostsAreRejected(t *testing.T) {
	s := newSite(t)
	req, _ := http.NewRequest("POST", s.URL+"/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	s.browser(t).do(req, 403)
}

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/stations/new": "/stations/new", "": "/dashboard", "//evil.com": "/dashboard",
		`/\evil.com`: "/dashboard", "https://evil.com": "/dashboard", "/\t/evil.com": "/dashboard",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestImportDjango(t *testing.T) {
	s := newSite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The password hash was made with Python's hashlib, as Django does.
	const hash = "pbkdf2_sha256$1000$somesalt$mzoueZ+wBY32ASYOv2eEtLqjdjumRzLW33TMR5qkeSI="
	_, err = old.Exec(`
		CREATE TABLE auth_user (id INTEGER, username TEXT, password TEXT, is_active bool, is_superuser bool, date_joined datetime);
		INSERT INTO auth_user VALUES (1, 'bless', '` + hash + `', 1, 1, '2025-03-22 13:36:07.490733'),
			(7, 'ike', '` + hash + `', 1, 0, '2025-03-22 13:36:07'), (8, 'locked', '` + hash + `', 0, 0, '2025-03-22 13:36:07');
		CREATE TABLE radio_radiostation (id INTEGER, name TEXT, description TEXT, stream_url TEXT, category TEXT, image TEXT, owner_id INTEGER, created_at datetime);
		INSERT INTO radio_radiostation VALUES (5, 'Orphan', 'd', 'https://example.com/a', NULL, 'stations/gone.tif', NULL, '2025-03-22 18:07:00.643249'),
			(9, 'Ike FM', 'd', 'https://example.com/b', 'music', 'stations/ike.png', 7, '2025-03-22 18:07:00');`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(dir, "stations"), 0o700)
	os.WriteFile(filepath.Join(dir, "stations/ike.png"), png, 0o600)

	if _, err := s.store.importDjango(t.Context(), path, dir, "nobody"); err == nil {
		t.Fatal("import with an unknown owner succeeded")
	}
	if users, _ := s.store.users(t.Context()); len(users) != 0 {
		t.Fatal("failed import left users behind")
	}
	report, err := s.store.importDjango(t.Context(), path, dir, "bless")
	if err != nil {
		t.Fatal(err)
	}
	contains(t, strings.Join(report, "\n"), "Orphan: imported without its image")
	contains(t, strings.Join(report, "\n"), "Imported 3 users and 2 stations.")
	if _, err := s.store.importDjango(t.Context(), path, dir, "bless"); err == nil {
		t.Fatal("second import succeeded")
	}

	b := s.browser(t)
	b.post("/login", 422, "username", "ike", "password", "wrong")
	b.post("/login", 422, "username", "locked", "password", "old password")
	b.post("/login", 200, "username", "ike", "password", "old password")
	contains(t, b.get("/dashboard/profile", 200), "22 March 2025")
	mine := b.get("/dashboard", 200)
	contains(t, mine, "Ike FM")
	if strings.Contains(mine, "Orphan") {
		t.Error("ike got the orphan station")
	}
	u, err := s.store.userByName(t.Context(), "ike")
	if err != nil || strings.HasPrefix(u.PasswordHash, djangoPrefix) {
		t.Errorf("hash not upgraded (err %v)", err)
	}
	b.post("/login", 200, "username", "ike", "password", "old password") // with the new hash
	b.post("/login", 200, "username", "bless", "password", "old password")
	contains(t, b.get("/admin", 200), "Orphan")
}

func TestSearchAndCategories(t *testing.T) {
	s := newSite(t)
	b := s.browser(t)
	b.signup("ama")
	b.saveStation("/stations/new", 200, "Highlife 100%", stream, nil)
	b.saveStation("/stations/new", 200, "Night Bus", stream, nil)
	guest := s.browser(t)
	for path, want := range map[string]int{"/?q=HIGH": 1, "/?q=100%25": 1, "/?q=%25": 1, "/?q=_": 0, "/?q=all+day": 2,
		"/?category=music": 2, "/?category=news": 0, "/?category=music&q=bus": 1, "/?category=bogus": 2} {
		if n := strings.Count(guest.get(path, 200), "<li data-station"); n != want {
			t.Errorf("%s shows %d stations, want %d", path, n, want)
		}
	}
	contains(t, guest.get("/?q=zzz", 200), "No station matches")
	page := guest.get("/stations/1", 200)
	contains(t, page, "More music")
	contains(t, page, "Night Bus")
}

func TestOffAir(t *testing.T) {
	s := newSite(t)
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	s.store.now = func() time.Time { return now }
	b := s.browser(t)
	b.signup("ama")
	b.saveStation("/stations/new", 200, "Sky", stream, nil)
	s.app.jobs.Wait()
	contains(t, b.get("/dashboard", 200), "On air")

	fail := func() {
		t.Helper()
		st, err := s.store.station(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		s.app.checkStation(t.Context(), st)
	}
	s.app.check = func(context.Context, string) StreamResult { return StreamResult{} }
	fail()
	if strings.Contains(b.get("/dashboard", 200), "is off air") {
		t.Error("one failure raised the alarm")
	}
	now = now.Add(5 * time.Minute)
	fail()
	contains(t, b.get("/dashboard", 200), "Its stream stopped answering 5 minutes ago")
	contains(t, b.get("/", 200), "Off air")

	// A result for an address that has since changed doesn't count.
	if err := s.store.recordCheck(t.Context(), 1, "https://old.example.com", true); err != nil {
		t.Fatal(err)
	}
	contains(t, b.get("/dashboard", 200), "is off air")
	s.app.check = func(context.Context, string) StreamResult { return StreamResult{OK: true} }
	b.saveStation("/stations/1/edit", 200, "Sky", stream+"?new", nil)
	s.app.jobs.Wait()
	if strings.Contains(b.get("/dashboard", 200), "is off air") {
		t.Error("still off air with a new, working address")
	}
	contains(t, b.saveStation("/stations/1/edit", 422, "Sky", "http://localhost:8000/stream", nil), "only works on your own computer")
}

func TestStreamChecker(t *testing.T) {
	kind, body, status := "audio/mpeg", "sound", 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", kind)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	defer srv.Close()

	c := newStreamChecker(true)
	for _, test := range []struct {
		kind, body string
		status     int
		ok         bool
		want       string
	}{
		{"audio/mpeg", "sound", 200, true, "The stream works"},
		{"audio/mpeg", "", 200, false, "sent no sound"},
		{"audio/mpeg", "sound", 404, false, "404"},
		{"text/html; charset=utf-8", "<p>", 200, false, "web page"},
		{"audio/x-mpegurl", "https://example.com/live", 200, false, "playlist file"},
		{"application/vnd.apple.mpegurl", "#EXTM3U\n#EXT-X-VERSION:3", 200, true, "The stream works"},
	} {
		kind, body, status = test.kind, test.body, test.status
		got := c.check(t.Context(), srv.URL)
		if got.OK != test.ok || !strings.Contains(got.Message, test.want) {
			t.Errorf("%+v: got %+v", test, got)
		}
	}

	// The guard itself, past the check of the address's spelling.
	kind, body, status = "audio/mpeg", "sound", 200
	guarded := newStreamChecker(false)
	guarded.allowPrivate = true
	if got := guarded.check(t.Context(), srv.URL); got.OK || got.Message != msgLocal {
		t.Errorf("private address was reached: %+v", got)
	}
	srv.Close()
	if got := c.check(t.Context(), srv.URL); got.OK || got.Message != msgNothing {
		t.Errorf("dead stream: %+v", got)
	}

	for ip, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1": true, "127.0.0.1": false, "10.1.2.3": false,
		"169.254.169.254": false, "::1": false, "::ffff:127.0.0.1": false, "fd00::1": false, "100.64.0.1": false, "0.0.0.0": false} {
		if isPublic(netip.MustParseAddr(ip)) != want {
			t.Errorf("isPublic(%s) = %v", ip, !want)
		}
	}
}

func TestOldDatabaseGainsColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(schema + `
		INSERT INTO users (username, password_hash, created_at) VALUES ('ama', '', 1);
		INSERT INTO stations (owner_id, name, description, stream_url, category, created_at) VALUES (1, 'Sky', 'd', 'u', '', 1);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // opening it again must be harmless
		s, err := openStore("", path)
		if err != nil {
			t.Fatal(err)
		}
		st, err := s.station(t.Context(), 1)
		if err != nil || st.Name != "Sky" || st.StreamStatus() != "Not checked yet" {
			t.Errorf("station = %+v, %v", st, err)
		}
		s.db.Close()
	}
}
