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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed templates static
var files embed.FS

const (
	sessionCookie  = "session"
	listenerCookie = "listener"
	maxImage       = 5 << 20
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
	store     *Store
	site      string
	pages     map[string]*template.Template
	assets    string // hash of static files, so browsers refetch them after a deploy
	dummyHash string
}

func newApp(store *Store, site string) (*App, error) {
	a := &App{store: store, site: site, pages: map[string]*template.Template{}}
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
		"initial": func(s string) string {
			r, _ := utf8.DecodeRuneInString(s)
			return strings.ToUpper(string(r))
		},
		"date":   func(t time.Time) string { return t.Format("2 January 2006") },
		"plural": plural,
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

// handler is a request handler that can fail; wrap turns errors into pages.
type handler func(w http.ResponseWriter, r *http.Request) error

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	open := func(pattern string, h handler) { mux.Handle(pattern, a.wrap(h)) }
	member := func(pattern string, h handler) { mux.Handle(pattern, a.wrap(requireUser(h))) }
	admin := func(pattern string, h handler) { mux.Handle(pattern, a.wrap(requireUser(requireAdmin(h)))) }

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

	member("GET /stations/new", a.newStation)
	member("POST /stations/new", a.newStation)
	member("GET /stations/{id}/edit", a.editStation)
	member("POST /stations/{id}/edit", a.editStation)
	member("POST /stations/{id}/delete", a.deleteStation)
	member("GET /dashboard", a.dashboard)
	member("GET /dashboard/analytics", a.analytics)
	member("GET /dashboard/stations", a.myStations)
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
		h.Set("Content-Security-Policy", "default-src 'self'; media-src http: https:; frame-ancestors 'none'; form-action 'self'; base-uri 'none'; object-src 'none'")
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

func (a *App) wrap(h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxImage+1<<20)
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
	guest := currentUser(r) == nil
	limit := 0
	if guest {
		limit = guestStations + 1 // one extra tells us whether there are more
	}
	stations, err := a.store.stations(r.Context(), limit, "")
	if err != nil {
		return err
	}
	more := guest && len(stations) > guestStations
	if more {
		stations = stations[:guestStations]
	}
	ensureListener(w, r)
	return a.render(w, r, http.StatusOK, "home", "", struct {
		Stations []*Station
		More     bool
	}{stations, more})
}

func (a *App) stationPage(w http.ResponseWriter, r *http.Request) error {
	st, err := a.stationFromPath(r)
	if err != nil {
		return err
	}
	ensureListener(w, r)
	return a.render(w, r, http.StatusOK, "station", st.Name, struct {
		Station *Station
		CanEdit bool
	}{st, canEdit(currentUser(r), st)})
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
	w.WriteHeader(http.StatusNoContent)
	return nil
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

type stationForm struct {
	Station    *Station
	Categories []Category
	Errors     []string
}

func (a *App) newStation(w http.ResponseWriter, r *http.Request) error {
	return a.stationForm(w, r, &Station{OwnerID: currentUser(r).ID}, "Add a station")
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
	img, errs := readStationForm(r, st)
	if len(errs) > 0 {
		form.Errors = errs
		return a.render(w, r, http.StatusUnprocessableEntity, "station_form", title, form)
	}
	if err := a.store.saveStation(r.Context(), st, img); err != nil {
		return err
	}
	http.Redirect(w, r, fmt.Sprintf("/stations/%d", st.ID), http.StatusSeeOther)
	return nil
}

var imageTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}

const imageTooBig = "Choose an image smaller than 5 MB."

// readStationForm copies the submitted fields into st and returns the uploaded
// image, if any, and what's wrong with the form.
func readStationForm(r *http.Request, st *Station) (*Image, []string) {
	if err := r.ParseMultipartForm(maxImage); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, []string{imageTooBig}
		}
		return nil, []string{"The form didn't arrive complete. Send it again."}
	}
	defer r.MultipartForm.RemoveAll()

	st.Name = strings.TrimSpace(r.PostFormValue("name"))
	st.Description = strings.TrimSpace(r.PostFormValue("description"))
	st.StreamURL = strings.TrimSpace(r.PostFormValue("stream_url"))
	st.Category = r.PostFormValue("category")

	var errs []string
	if n := utf8.RuneCountInString(st.Name); n == 0 || n > 80 {
		errs = append(errs, "Give the station a name of up to 80 characters.")
	}
	if n := utf8.RuneCountInString(st.Description); n == 0 || n > 1000 {
		errs = append(errs, "Describe the station in up to 1,000 characters.")
	}
	if u, err := url.Parse(st.StreamURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(st.StreamURL) > 500 {
		errs = append(errs, "Enter the full stream address, starting with https:// or http://.")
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
	to := "/dashboard/stations"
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
	Bars     []bar
	Max      int64
	From, To string
}

const chartHeight = 100

func newChart(now time.Time, counts []int64) chart {
	date := func(i int) string { return now.UTC().AddDate(0, 0, i-statsDays+1).Format("2 Jan") }
	c := chart{From: date(0), To: date(statsDays - 1)}
	for _, n := range counts {
		c.Max = max(c.Max, n)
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

func (a *App) ownStations(r *http.Request) ([]*Station, error) {
	return a.store.stations(r.Context(), 0, "s.owner_id = ?", currentUser(r).ID)
}

func (a *App) dashboard(w http.ResponseWriter, r *http.Request) error {
	stations, err := a.ownStations(r)
	if err != nil {
		return err
	}
	daily, err := a.store.dailyPlays(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	var d struct {
		Stations, Listeners, Active, Plays int64
		Chart                              chart
	}
	d.Stations = int64(len(stations))
	for _, s := range stations {
		d.Listeners += s.Listeners
		d.Plays += s.Plays
		if s.Listeners > 0 {
			d.Active++
		}
	}
	total := make([]int64, statsDays)
	for _, counts := range daily {
		for i, n := range counts {
			total[i] += n
		}
	}
	d.Chart = newChart(a.store.now(), total)
	return a.render(w, r, http.StatusOK, "dashboard", "Dashboard", d)
}

func (a *App) analytics(w http.ResponseWriter, r *http.Request) error {
	stations, err := a.ownStations(r)
	if err != nil {
		return err
	}
	daily, err := a.store.dailyPlays(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	type row struct {
		*Station
		Chart chart
	}
	var rows []row
	for _, s := range stations {
		rows = append(rows, row{s, newChart(a.store.now(), daily[s.ID])})
	}
	return a.render(w, r, http.StatusOK, "analytics", "Analytics", rows)
}

func (a *App) myStations(w http.ResponseWriter, r *http.Request) error {
	stations, err := a.ownStations(r)
	if err != nil {
		return err
	}
	return a.render(w, r, http.StatusOK, "my_stations", "Your stations", stations)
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
	if err := a.store.deleteUser(r.Context(), id); err != nil {
		return err
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
	return nil
}
