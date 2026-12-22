package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed templates static
var files embed.FS

const (
	sessionCookie  = "session"
	listenerCookie = "listener"
	maxImage       = 5 << 20
	maxForm        = maxImage + 1<<20
	dialStations   = 6 // how many fit on the dial
	guestStations  = 5 // how many stations the home page shows before login
)

type Category struct{ Value, Label string }

var categories = []Category{{"music", "Music"}, {"news", "News"}, {"sports", "Sports"}, {"talk", "Talk radio"}}

func categoryLabel(value string) string {
	for _, c := range categories {
		if c.Value == value {
			return c.Label
		}
	}
	return ""
}

type App struct {
	store      *Store
	streams    *StreamChecker
	check      func(context.Context, string) StreamResult // streams.check, except in tests
	jobs       sync.WaitGroup                             // checks started by saving a station
	hub        *Hub
	live       LiveAddress
	musicLimit int64 // bytes per station
	site       string
	pages      map[string]*template.Template
	assets     string // hash of static files, so browsers refetch them after a deploy
	dummyHash  string
}

func newApp(store *Store, streams *StreamChecker, site string) (*App, error) {
	a := &App{store: store, streams: streams, check: streams.check, hub: newHub(store), musicLimit: 200 << 20, site: site, pages: map[string]*template.Template{}}
	store.isLive = a.hub.isLive
	h := sha256.New()
	err := fs.WalkDir(files, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(path)
		h.Write(b)
		return err
	})
	if err != nil {
		return nil, err
	}
	a.assets = hex.EncodeToString(h.Sum(nil))[:12]

	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	funcs := template.FuncMap{
		"category": categoryLabel,
		"art":      artFor,
		"lower":    strings.ToLower,
		"ago":      func(t time.Time) string { return ago(store.now().Sub(t)) },
		"join":     joinNonEmpty,
		"clock":    clockTime,
		"mb":       megabytes,
		"date":     func(t time.Time) string { return t.Format("2 January 2006") },
		"plural":   plural,
	}
	for _, name := range names {
		if name == "templates/layout.html" {
			continue
		}
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(files, "templates/layout.html", name)
		if err != nil {
			return nil, err
		}
		a.pages[strings.TrimSuffix(strings.TrimPrefix(name, "templates/"), ".html")] = t
	}
	a.dummyHash, err = hashPassword(randomToken())
	return a, err
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.FormatInt(n, 10) + " " + many
}

func joinNonEmpty(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), ", ")
}

func ago(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return "a minute ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return plural(int64(d.Hours()), "hour", "hours") + " ago"
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

// Art is a picture for stations that have none, drawn on an 80 by 80 square.
type Art struct{ Ground, Ink, Path string }

var (
	artColors = [][2]string{{"#f6bd4a", "#173f6b"}, {"#173f6b", "#edf2f7"}, {"#1f6b57", "#edf2f7"}, {"#0d2947", "#f6bd4a"},
		{"#cf2e1f", "#ffffff"}, {"#b9d2e8", "#173f6b"}, {"#edc9a4", "#7a2417"}}
	artPaths = []string{
		"M0 80A40 40 0 0 1 80 80ZM20 20h40v12H20z",
		"M14 16h52v8H14zM14 32h52v8H14zM14 48h34v8H14z",
		"M52 12a28 28 0 1 0 16 44A24 24 0 0 1 52 12z",
		"M40 10a30 30 0 0 1 0 60z",
		"M0 44q10-10 20 0t20 0t20 0t20 0v36H0z",
	}
)

func artFor(id int64) Art {
	c := artColors[id%int64(len(artColors))]
	return Art{c[0], c[1], artPaths[id%int64(len(artPaths))]}
}

// handler is a request handler that can fail; wrap turns errors into pages.
type handler func(w http.ResponseWriter, r *http.Request) error

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	open := func(pattern string, h handler) { mux.Handle(pattern, a.wrap(maxForm, h)) }
	member := func(pattern string, h handler) { mux.Handle(pattern, a.wrap(maxForm, requireUser(h))) }
	admin := func(pattern string, h handler) { mux.Handle(pattern, a.wrap(maxForm, requireUser(requireAdmin(h)))) }

	static := http.FileServerFS(files)
	mux.HandleFunc("GET /static/{file}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		static.ServeHTTP(w, r)
	})

	open("GET /{$}", a.home)
	open("GET /signup", a.signupForm)
	open("POST /signup", a.signup)
	open("GET /login", a.loginForm)
	open("POST /login", a.login)
	open("POST /logout", a.logout)
	open("GET /stations/{id}", a.stationPage)
	open("GET /stations/{id}/image", a.stationImage)
	open("POST /stations/{id}/ping", a.ping)
	open("GET /listen/{id}", a.listen)

	member("POST /stations/check", a.checkStream)
	member("GET /stations/new", a.newStation)
	member("POST /stations/new", a.newStation)
	member("GET /stations/{id}/edit", a.editStation)
	member("POST /stations/{id}/edit", a.editStation)
	member("POST /stations/{id}/delete", a.deleteStation)
	member("GET /stations/{id}/broadcast", a.broadcastPage)
	member("POST /stations/{id}/key", a.resetStreamKey)
	member("POST /stations/{id}/shuffle", a.setShuffle)
	mux.Handle("POST /stations/{id}/tracks", a.wrap(maxUpload, requireUser(a.uploadTracks)))
	member("POST /stations/{id}/tracks/{track}/{action}", a.changeTrack)
	member("GET /dashboard", a.dashboard)
	member("GET /dashboard/profile", a.profile)
	member("POST /dashboard/profile", a.changePassword)

	admin("GET /admin", a.admin)
	admin("POST /admin/users/{id}/delete", a.deleteUser)

	open("/", func(http.ResponseWriter, *http.Request) error { return errNotFound })

	// Rejects form posts coming from other websites (CSRF).
	return secureHeaders(http.NewCrossOriginProtection().Handler(mux))
}

func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; media-src 'self' http: https:; frame-ancestors 'none'; form-action 'self'; base-uri 'none'; object-src 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

type userKey struct{}

func currentUser(r *http.Request) *User {
	u, _ := r.Context().Value(userKey{}).(*User)
	return u
}

// wrap also refuses to read more than limit bytes of a request.
func (a *App) wrap(limit int64, h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		err := func() error {
			if c, err := r.Cookie(sessionCookie); err == nil {
				u, err := a.store.userBySession(r.Context(), hashToken(c.Value))
				if err != nil && !errors.Is(err, errNotFound) {
					return err
				}
				if err == nil {
					r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
				}
			}
			return h(w, r)
		}()
		switch {
		case err == nil:
		case errors.Is(err, errNotFound):
			a.errorPage(w, r, http.StatusNotFound, "Nothing on this frequency", "This page or station doesn't exist, or it has been removed.")
		default:
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			a.errorPage(w, r, http.StatusInternalServerError, "The page couldn't load", "Something failed on our side. Try again in a moment.")
		}
	})
}

func (a *App) errorPage(w http.ResponseWriter, r *http.Request, status int, title, message string) {
	if err := a.render(w, r, status, "error", title, message); err != nil {
		log.Printf("error page: %v", err)
		http.Error(w, title, status)
	}
}

func requireUser(h handler) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if currentUser(r) == nil {
			next := "/dashboard"
			if r.Method == http.MethodGet {
				next = r.URL.Path
			}
			http.Redirect(w, r, "/login?next="+url.QueryEscape(next), http.StatusSeeOther)
			return nil
		}
		w.Header().Set("Cache-Control", "no-store")
		return h(w, r)
	}
}

func requireAdmin(h handler) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !currentUser(r).IsAdmin {
			return errNotFound
		}
		return h(w, r)
	}
}

type view struct {
	Site, Title, Path, Assets string
	User                      *User
	Data                      any
}

func (a *App) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data any) error {
	var buf bytes.Buffer
	if err := a.pages[page].Execute(&buf, view{a.site, title, r.URL.Path, a.assets, currentUser(r), data}); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, err := buf.WriteTo(w)
	if err != nil {
		log.Printf("write %s: %v", r.URL.Path, err) // the visitor went away
	}
	return nil
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, errNotFound
	}
	return id, nil
}

// Accounts

func randomToken() string { return rand.Text() + rand.Text() }

// hashToken lets the database hold sessions without holding usable tokens.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	token := randomToken()
	if err := a.store.createSession(r.Context(), hashToken(token), userID); err != nil {
		return err
	}
	setCookie(w, r, sessionCookie, token, int(sessionLength.Seconds()))
	return nil
}

type accountForm struct {
	Username, Next string
	Errors         []string
}

// localPath keeps redirects after login on this site.
func localPath(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return "/dashboard"
	}
	return next
}

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,30}$`)

func passwordErrors(username, password, confirm string) []string {
	var errs []string
	switch {
	case utf8.RuneCountInString(password) < 8:
		errs = append(errs, "Use a password of at least 8 characters.")
	case len(password) > 72: // bcrypt's limit
		errs = append(errs, "Use a password of at most 72 characters.")
	case strings.EqualFold(password, username):
		errs = append(errs, "Use a password that is different from your username.")
	}
	if password != confirm {
		errs = append(errs, "The two passwords don't match.")
	}
	return errs
}

func (a *App) signupForm(w http.ResponseWriter, r *http.Request) error {
	return a.render(w, r, http.StatusOK, "signup", "Sign up", accountForm{})
}

func (a *App) signup(w http.ResponseWriter, r *http.Request) error {
	form := accountForm{Username: strings.TrimSpace(r.PostFormValue("username"))}
	password := r.PostFormValue("password")
	if !usernameRe.MatchString(form.Username) {
		form.Errors = append(form.Errors, "Use a username of 3 to 30 letters, numbers, dots, dashes or underscores.")
	}
	form.Errors = append(form.Errors, passwordErrors(form.Username, password, r.PostFormValue("confirm"))...)
	if len(form.Errors) == 0 {
		hash, err := hashPassword(password)
		if err != nil {
			return err
		}
		id, err := a.store.createUser(r.Context(), form.Username, hash)
		if err == nil {
			if err := a.startSession(w, r, id); err != nil {
				return err
			}
			http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
			return nil
		}
		if !errors.Is(err, errNameTaken) {
			return err
		}
		form.Errors = append(form.Errors, "That username is taken. Try another.")
	}
	return a.render(w, r, http.StatusUnprocessableEntity, "signup", "Sign up", form)
}

func (a *App) loginForm(w http.ResponseWriter, r *http.Request) error {
	return a.render(w, r, http.StatusOK, "login", "Log in", accountForm{Next: r.URL.Query().Get("next")})
}

func (a *App) login(w http.ResponseWriter, r *http.Request) error {
	form := accountForm{Username: strings.TrimSpace(r.PostFormValue("username")), Next: r.PostFormValue("next")}
	hash := a.dummyHash // so unknown usernames take as long as wrong passwords
	u, err := a.store.userByName(r.Context(), form.Username)
	if err == nil {
		hash = u.PasswordHash
	} else if !errors.Is(err, errNotFound) {
		return err
	}
	password := r.PostFormValue("password")
	if !checkPassword(hash, password) || u == nil {
		form.Errors = []string{"The username or password is wrong."}
		return a.render(w, r, http.StatusUnprocessableEntity, "login", "Log in", form)
	}
	// Move accounts imported from Django to our own hash. Passwords beyond
	// bcrypt's limit keep the old one.
	if strings.HasPrefix(hash, djangoPrefix) && len(password) <= 72 {
		if hash, err = hashPassword(password); err != nil {
			return err
		}
		if err := a.store.setHash(r.Context(), u.ID, hash); err != nil {
			return err
		}
	}
	if err := a.startSession(w, r, u.ID); err != nil {
		return err
	}
	http.Redirect(w, r, localPath(form.Next), http.StatusSeeOther)
	return nil
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := a.store.deleteSession(r.Context(), hashToken(c.Value)); err != nil {
			return err
		}
	}
	setCookie(w, r, sessionCookie, "", -1)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

type profileData struct {
	Errors []string
	Saved  bool
}

func (a *App) profile(w http.ResponseWriter, r *http.Request) error {
	return a.render(w, r, http.StatusOK, "profile", "Profile", profileData{Saved: r.URL.Query().Has("saved")})
}

func (a *App) changePassword(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	password := r.PostFormValue("password")
	errs := passwordErrors(u.Username, password, r.PostFormValue("confirm"))
	if !checkPassword(u.PasswordHash, r.PostFormValue("current")) {
		errs = append([]string{"Your current password is wrong."}, errs...)
	}
	if len(errs) > 0 {
		return a.render(w, r, http.StatusUnprocessableEntity, "profile", "Profile", profileData{Errors: errs})
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	if err := a.store.setPassword(r.Context(), u.ID, hash); err != nil {
		return err
	}
	if err := a.startSession(w, r, u.ID); err != nil {
		return err
	}
	http.Redirect(w, r, "/dashboard/profile?saved", http.StatusSeeOther)
	return nil
}

// Listening

// ensureListener gives each browser an anonymous ID so that its pings count once.
func ensureListener(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(listenerCookie); err != nil {
		setCookie(w, r, listenerCookie, rand.Text(), 365*24*3600)
	}
}

func (a *App) home(w http.ResponseWriter, r *http.Request) error {
	query := strings.TrimSpace(r.FormValue("q"))
	category := r.FormValue("category")
	var where []string
	var args []any
	if categoryLabel(category) != "" {
		where, args = append(where, "s.category = ?"), append(args, category)
	} else {
		category = ""
	}
	if query != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.ToLower(query)) + "%"
		where = append(where, `(LOWER(s.name) LIKE ? ESCAPE '\' OR LOWER(s.description) LIKE ? ESCAPE '\' OR LOWER(s.location) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	guest := currentUser(r) == nil
	limit := 0
	if guest {
		limit = guestStations + 1 // one extra tells us whether there are more
	}
	stations, err := a.store.stations(r.Context(), limit, strings.Join(where, " AND "), args...)
	if err != nil {
		return err
	}
	more := guest && len(stations) > guestStations
	if more {
		stations = stations[:guestStations]
	}
	ensureListener(w, r)
	return a.render(w, r, http.StatusOK, "home", "", struct {
		Stations, Dial  []*Station
		More            bool
		Query, Category string
		Categories      []Category
	}{stations, stations[:min(len(stations), dialStations)], more, query, category, categories})
}

func (a *App) stationPage(w http.ResponseWriter, r *http.Request) error {
	st, err := a.stationFromPath(r)
	if err != nil {
		return err
	}
	var similar []*Station
	if st.Category != "" {
		similar, err = a.store.stations(r.Context(), 3, "s.category = ? AND s.id <> ?", st.Category, st.ID)
		if err != nil {
			return err
		}
	}
	ensureListener(w, r)
	return a.render(w, r, http.StatusOK, "station", st.Name, struct {
		Station *Station
		Similar []*Station
		CanEdit bool
	}{st, similar, canEdit(currentUser(r), st)})
}

func (a *App) stationImage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	img, err := a.store.image(r.Context(), id)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", img.ContentType)
	w.Header().Set("Cache-Control", "public, max-age=86400") // the URL carries a version
	w.Write(img.Data)
	return nil
}

func (a *App) ping(w http.ResponseWriter, r *http.Request) error {
	st, err := a.stationFromPath(r)
	if err != nil {
		return err
	}
	c, err := r.Cookie(listenerCookie)
	if err != nil || len(c.Value) != 26 { // the length of rand.Text
		http.Error(w, "missing listener cookie", http.StatusBadRequest)
		return nil
	}
	if err := a.store.ping(r.Context(), st.ID, c.Value); err != nil {
		return err
	}
	return writeJSON(w, map[string]string{"playing": a.nowPlaying(st)})
}

// Managing stations

func (a *App) stationFromPath(r *http.Request) (*Station, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	return a.store.station(r.Context(), id)
}

func canEdit(u *User, st *Station) bool {
	return u != nil && (u.ID == st.OwnerID || u.IsAdmin)
}

func (a *App) editableStation(r *http.Request) (*Station, error) {
	st, err := a.stationFromPath(r)
	if err == nil && !canEdit(currentUser(r), st) {
		return nil, errNotFound
	}
	return st, err
}

// checkStream answers the form's "Test stream" button.
func (a *App) checkStream(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, a.check(r.Context(), expandStream(r.PostFormValue("stream_url"))))
}

type stationForm struct {
	Station    *Station
	Categories []Category
	Errors     []string
}

func (a *App) newStation(w http.ResponseWriter, r *http.Request) error {
	return a.stationForm(w, r, &Station{OwnerID: currentUser(r).ID, Hosted: true}, "Add a station")
}

func (a *App) editStation(w http.ResponseWriter, r *http.Request) error {
	st, err := a.editableStation(r)
	if err != nil {
		return err
	}
	return a.stationForm(w, r, st, "Edit station")
}

func (a *App) stationForm(w http.ResponseWriter, r *http.Request, st *Station, title string) error {
	form := stationForm{Station: st, Categories: categories}
	if r.Method != http.MethodPost {
		return a.render(w, r, http.StatusOK, "station_form", title, form)
	}
	wasHosted := st.Hosted && st.ID != 0
	img, errs := a.readStationForm(r, st)
	if len(errs) > 0 {
		form.Errors = errs
		return a.render(w, r, http.StatusUnprocessableEntity, "station_form", title, form)
	}
	if err := a.store.saveStation(r.Context(), st, img); err != nil {
		return err
	}
	if wasHosted && !st.Hosted {
		a.hub.silence(st.ID)
	}
	a.jobs.Go(func() { a.checkStation(context.Background(), st) })
	if st.Hosted && !wasHosted {
		return backToBroadcast(w, r, st) // to go live or add music
	}
	http.Redirect(w, r, fmt.Sprintf("/stations/%d", st.ID), http.StatusSeeOther)
	return nil
}

var imageTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}

const imageTooBig = "Choose an image smaller than 5 MB."

// readStationForm copies the submitted fields into st and returns the uploaded
// image, if any, and what's wrong with the form.
func (a *App) readStationForm(r *http.Request, st *Station) (*Image, []string) {
	if err := r.ParseMultipartForm(maxImage); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, []string{imageTooBig}
		}
		return nil, []string{"The form didn't arrive complete. Send it again."}
	}
	defer r.MultipartForm.RemoveAll()

	st.Name = strings.TrimSpace(r.PostFormValue("name"))
	st.Description = strings.TrimSpace(r.PostFormValue("description"))
	st.Hosted = r.PostFormValue("source") == "hosted"
	st.StreamURL = ""
	if !st.Hosted {
		st.StreamURL = expandStream(r.PostFormValue("stream_url"))
	} else if st.StreamKey == "" {
		st.StreamKey = newStreamKey()
	}
	st.Category = r.PostFormValue("category")
	st.Location = strings.TrimSpace(r.PostFormValue("location"))
	st.Language = strings.TrimSpace(r.PostFormValue("language"))
	st.Website = strings.TrimSpace(r.PostFormValue("website"))

	var errs []string
	if n := utf8.RuneCountInString(st.Name); n == 0 || n > 80 {
		errs = append(errs, "Give the station a name of up to 80 characters.")
	}
	if n := utf8.RuneCountInString(st.Description); n == 0 || n > 1000 {
		errs = append(errs, "Describe the station in up to 1,000 characters.")
	}
	if msg := a.streams.addressError(st.StreamURL); !st.Hosted && msg != "" {
		errs = append(errs, msg)
	}
	if utf8.RuneCountInString(st.Location) > 80 || utf8.RuneCountInString(st.Language) > 80 {
		errs = append(errs, "Keep the place and the language under 80 characters each.")
	}
	if st.Website != "" {
		if u, err := url.Parse(st.Website); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(st.Website) > 500 {
			errs = append(errs, "Enter the full website address, starting with https://.")
		}
	}
	if st.Category != "" && categoryLabel(st.Category) == "" {
		errs = append(errs, "Choose a category from the list.")
	}

	file, header, err := r.FormFile("image")
	if errors.Is(err, http.ErrMissingFile) {
		return nil, errs
	}
	if err != nil {
		return nil, append(errs, "The image couldn't be read. Choose it again.")
	}
	defer file.Close()
	if header.Size > maxImage {
		return nil, append(errs, imageTooBig)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, append(errs, "The image couldn't be read. Choose it again.")
	}
	img := &Image{ContentType: http.DetectContentType(data), Data: data}
	if imageTypes[img.ContentType] {
		return img, errs
	}
	return nil, append(errs, "Choose a JPEG, PNG, GIF or WebP image.")
}

func (a *App) deleteStation(w http.ResponseWriter, r *http.Request) error {
	st, err := a.editableStation(r)
	if err != nil {
		return err
	}
	if err := a.store.deleteStation(r.Context(), st.ID); err != nil {
		return err
	}
	a.hub.silence(st.ID)
	to := "/dashboard"
	if st.OwnerID != currentUser(r).ID {
		to = "/admin"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

// Dashboard

type bar struct {
	X, Y, H int64
	Label   string
}

type chart struct {
	Bars  []bar
	Width int
	Max   int64
	Total int64
	From  string
}

const chartHeight = 100

// newChart draws one bar per day, the last being today.
func newChart(now time.Time, counts []int64) chart {
	date := func(i int) string { return now.UTC().AddDate(0, 0, i-len(counts)+1).Format("2 January") }
	c := chart{Width: len(counts) * 20, From: date(0)}
	for _, n := range counts {
		c.Max = max(c.Max, n)
		c.Total += n
	}
	for i, n := range counts {
		if n == 0 {
			continue
		}
		h := max(n*chartHeight/c.Max, 2)
		c.Bars = append(c.Bars, bar{int64(i) * 20, chartHeight - h, h, date(i) + ": " + plural(n, "play", "plays")})
	}
	return c
}

func (a *App) dashboard(w http.ResponseWriter, r *http.Request) error {
	user := currentUser(r)
	stations, err := a.store.stations(r.Context(), 0, "s.owner_id = ?", user.ID)
	if err != nil {
		return err
	}
	daily, err := a.store.dailyPlays(r.Context(), user.ID)
	if err != nil {
		return err
	}
	d := struct {
		Stations  []*Station
		Listeners int64
		Days      int
		Selected  int64 // the station in the chart, 0 for all
		Chart     chart
	}{Stations: stations, Days: statsDays}
	if r.FormValue("days") == "7" {
		d.Days = 7
	}
	for _, s := range stations {
		d.Listeners += s.Listeners
		if r.FormValue("station") == strconv.FormatInt(s.ID, 10) {
			d.Selected = s.ID
		}
	}
	total := make([]int64, statsDays)
	for id, counts := range daily {
		if d.Selected != 0 && d.Selected != id {
			continue
		}
		for i, n := range counts {
			total[i] += n
		}
	}
	d.Chart = newChart(a.store.now(), total[statsDays-d.Days:])
	return a.render(w, r, http.StatusOK, "dashboard", "Your stations", d)
}

// Admin

func (a *App) admin(w http.ResponseWriter, r *http.Request) error {
	stations, err := a.store.stations(r.Context(), 0, "")
	if err != nil {
		return err
	}
	users, err := a.store.users(r.Context())
	if err != nil {
		return err
	}
	return a.render(w, r, http.StatusOK, "admin", "Admin", struct {
		Stations []*Station
		Users    []*User
	}{stations, users})
}

func (a *App) deleteUser(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if id == currentUser(r).ID {
		a.errorPage(w, r, http.StatusUnprocessableEntity, "You can't delete your own account", "Ask another admin to delete it.")
		return nil
	}
	stations, err := a.store.stations(r.Context(), 0, "s.owner_id = ?", id)
	if err != nil {
		return err
	}
	if err := a.store.deleteUser(r.Context(), id); err != nil {
		return err
	}
	for _, st := range stations {
		a.hub.silence(st.ID)
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
	return nil
}
