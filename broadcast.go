package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	maxTrack  = 50 << 20
	maxUpload = 250 << 20 // for one form, which can hold several tracks
)

// LiveAddress is where broadcasting apps connect. A zero Port means that this
// server takes no live shows.
type LiveAddress struct {
	Host string // "" means the host in the visitor's address bar
	Port int
}

func newStreamKey() string { return strings.ToLower(rand.Text()[:20]) }

// listen sends a station's sound for as long as the listener stays.
func (a *App) listen(w http.ResponseWriter, r *http.Request) error {
	st, err := a.stationFromPath(r)
	if err != nil {
		return err
	}
	if !st.Hosted {
		http.Redirect(w, r, st.StreamURL, http.StatusFound)
		return nil
	}
	if st.OffAir() {
		http.Error(w, "This station is off air.", http.StatusServiceUnavailable)
		return nil
	}
	h := w.Header()
	h.Set("Content-Type", "audio/mpeg")
	h.Set("Cache-Control", "no-store")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Accel-Buffering", "no") // nginx would hold the sound back
	if r.Method == http.MethodHead {
		return nil
	}
	queue, leave := a.hub.listen(st.ID)
	defer leave()
	conn := http.NewResponseController(w)
	for {
		select {
		case <-r.Context().Done():
			return nil
		case chunk, ok := <-queue:
			if !ok {
				return nil
			}
			// The server's own limit is for pages, which end.
			if err := conn.SetWriteDeadline(time.Now().Add(20 * time.Second)); err != nil {
				return err
			}
			if _, err := w.Write(chunk); err != nil {
				return nil // the listener went away
			}
			if err := conn.Flush(); err != nil {
				return nil
			}
		}
	}
}

// nowPlaying is what the player shows while a station plays.
func (a *App) nowPlaying(st *Station) string {
	if !st.Hosted {
		return "Playing live"
	}
	live, title := a.hub.nowPlaying(st.ID)
	switch {
	case live && title != "":
		return "Live: " + title
	case live:
		return "Playing live"
	case title != "":
		return title
	}
	return "Playing"
}

type broadcastPage struct {
	Station      *Station
	Tracks       []*Track
	Used, Limit  int64
	Host, Mount  string
	Port         int
	Errors       []string
	Live         bool
	NowPlaying   string
	TotalLasting time.Duration
}

func (a *App) broadcastPage(w http.ResponseWriter, r *http.Request) error {
	st, err := a.hostedStation(r)
	if err != nil {
		return err
	}
	return a.renderBroadcast(w, r, st, http.StatusOK, nil)
}

func (a *App) renderBroadcast(w http.ResponseWriter, r *http.Request, st *Station, status int, errs []string) error {
	tracks, err := a.store.tracks(r.Context(), st.ID)
	if err != nil {
		return err
	}
	host := a.live.Host
	if host == "" {
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		} else {
			host = r.Host
		}
	}
	p := broadcastPage{Station: st, Tracks: tracks, Limit: a.musicLimit, Host: host, Port: a.live.Port,
		Mount: fmt.Sprintf("%s%d", mountPrefix, st.ID), Errors: errs}
	p.Live, p.NowPlaying = a.hub.nowPlaying(st.ID)
	for _, t := range tracks {
		p.Used += t.Size
		p.TotalLasting += t.Duration
	}
	return a.render(w, r, status, "broadcast", "Broadcast "+st.Name, p)
}

func (a *App) hostedStation(r *http.Request) (*Station, error) {
	st, err := a.editableStation(r)
	if err == nil && !st.Hosted {
		return nil, errNotFound
	}
	return st, err
}

func backToBroadcast(w http.ResponseWriter, r *http.Request, st *Station) error {
	http.Redirect(w, r, fmt.Sprintf("/stations/%d/broadcast", st.ID), http.StatusSeeOther)
	return nil
}

func (a *App) resetStreamKey(w http.ResponseWriter, r *http.Request) error {
	st, err := a.hostedStation(r)
	if err != nil {
		return err
	}
	if err := a.store.setStreamKey(r.Context(), st.ID, newStreamKey()); err != nil {
		return err
	}
	if st.Live {
		a.hub.silence(st.ID) // whoever has the old password is out
	}
	return backToBroadcast(w, r, st)
}

func (a *App) setShuffle(w http.ResponseWriter, r *http.Request) error {
	st, err := a.hostedStation(r)
	if err != nil {
		return err
	}
	if err := a.store.setShuffle(r.Context(), st.ID, r.PostFormValue("shuffle") == "1"); err != nil {
		return err
	}
	return backToBroadcast(w, r, st)
}

func (a *App) uploadTracks(w http.ResponseWriter, r *http.Request) error {
	// Music takes longer to arrive than the server allows for ordinary forms.
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(20 * time.Minute)); err != nil {
		return err
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(21 * time.Minute)); err != nil {
		return err
	}
	st, err := a.hostedStation(r)
	if err != nil {
		return err
	}
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		msg := "The upload didn't arrive complete. Try again."
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			msg = "That is too much for one upload. Send up to 250 MB at a time."
		}
		return a.renderBroadcast(w, r, st, http.StatusUnprocessableEntity, []string{msg})
	}
	defer r.MultipartForm.RemoveAll()
	uploads := r.MultipartForm.File["tracks"]
	if len(uploads) == 0 {
		return a.renderBroadcast(w, r, st, http.StatusUnprocessableEntity, []string{"Choose one or more MP3 files first."})
	}
	var errs []string
	for _, header := range uploads {
		name := cleanTitle(strings.TrimSuffix(header.Filename, filepath.Ext(header.Filename)))
		switch err := a.addTrack(r, st, name, header); {
		case err == nil:
		case errors.Is(err, errNotMP3):
			errs = append(errs, name+" isn't an MP3 file. Save it as MP3 and upload it again.")
		case errors.Is(err, errTooBig):
			errs = append(errs, name+" is larger than 50 MB.")
		case errors.Is(err, errFull):
			errs = append(errs, "There's no room left for "+name+". Delete some tracks first.")
		default:
			log.Printf("upload to station %d: %v", st.ID, err)
			errs = append(errs, name+" couldn't be saved. Try again.")
		}
	}
	if len(errs) > 0 {
		return a.renderBroadcast(w, r, st, http.StatusUnprocessableEntity, errs)
	}
	return backToBroadcast(w, r, st)
}

var errTooBig = errors.New("track too big")

func (a *App) addTrack(r *http.Request, st *Station, name string, header *multipart.FileHeader) error {
	if header.Size > maxTrack {
		return errTooBig
	}
	file, err := header.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	duration, err := measureMP3(file)
	if err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if title := readTitle(file); title != "" {
		name = title
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return a.store.addTrack(r.Context(), &Track{StationID: st.ID, Title: name, Size: header.Size, Duration: duration}, file, a.musicLimit)
}

func (a *App) changeTrack(w http.ResponseWriter, r *http.Request) error {
	st, err := a.hostedStation(r)
	if err != nil {
		return err
	}
	var track int64
	if _, err := fmt.Sscan(r.PathValue("track"), &track); err != nil {
		return errNotFound
	}
	switch r.PathValue("action") {
	case "delete":
		err = a.store.deleteTrack(r.Context(), st.ID, track)
	case "up":
		err = a.store.moveTrackUp(r.Context(), st.ID, track)
	default:
		err = errNotFound
	}
	if err != nil {
		return err
	}
	return backToBroadcast(w, r, st)
}

func writeJSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}

var radioCoID = regexp.MustCompile(`^s[0-9a-f]{10}$`)

// expandStream lets people enter just their Radio.co station ID.
func expandStream(address string) string {
	address = strings.TrimSpace(address)
	if id := strings.ToLower(address); radioCoID.MatchString(id) {
		return "https://streams.radio.co/" + id + "/listen"
	}
	return address
}

func clockTime(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func megabytes(n int64) string { return fmt.Sprintf("%d", (n+1<<19)>>20) }
