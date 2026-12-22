package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	liveSilence  = 20 * time.Second // a live show that sends nothing for this long is over
	maxHeaders   = 16 << 10
	mountPrefix  = "/station-"
	sourceUser   = "source"
	wrongKeyWait = time.Second
)

// serveLive accepts live shows from broadcasting apps such as BUTT and Mixxx.
// They speak Icecast's protocol, which looks like HTTP but isn't quite, so it
// has a port of its own and is parsed by hand. It returns when ln closes.
func (a *App) serveLive(ln net.Listener) {
	slots := make(chan struct{}, 200)
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			log.Printf("live: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { conn.Close(); <-slots }()
				a.handleSource(conn)
			}()
		default:
			conn.Close()
		}
	}
}

func (a *App) handleSource(conn net.Conn) {
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	limited := &io.LimitedReader{R: conn, N: maxHeaders}
	r := bufio.NewReader(limited)
	text := textproto.NewReader(r)
	reply := func(status, body string) {
		fmt.Fprintf(conn, "HTTP/1.0 %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, len(body), body)
	}
	line, err := text.ReadLine()
	if err != nil {
		return
	}
	method, rest, _ := strings.Cut(line, " ")
	target, _, _ := strings.Cut(rest, " ")
	header, err := text.ReadMIMEHeader()
	if err != nil {
		return
	}
	u, err := url.ParseRequestURI(target)
	if err != nil {
		reply("400 Bad Request", "Bad address")
		return
	}
	mount := u.Path
	metadata := method == http.MethodGet && u.Path == "/admin/metadata"
	if metadata {
		mount = u.Query().Get("mount")
	} else if method != "SOURCE" && method != http.MethodPut {
		reply("404 Not Found", "This port is for broadcasting apps.")
		return
	}

	st, err := a.stationForSource(mount, header)
	if err != nil {
		time.Sleep(wrongKeyWait)
		fmt.Fprint(conn, "HTTP/1.0 401 Unauthorized\r\nWWW-Authenticate: Basic realm=\"Icecast2 Server\"\r\nConnection: close\r\n\r\n")
		return
	}
	if metadata {
		a.hub.setTitle(st.ID, u.Query().Get("song"))
		reply("200 OK", "<?xml version=\"1.0\"?>\n<iceresponse><message>Metadata update successful</message><return>1</return></iceresponse>\n")
		return
	}
	if kind, _, _ := strings.Cut(header.Get("Content-Type"), ";"); kind != "audio/mpeg" && kind != "audio/mp3" {
		reply("403 Content-type not supported", "Set the codec to MP3.")
		return
	}

	if strings.EqualFold(header.Get("Expect"), "100-continue") {
		fmt.Fprint(conn, "HTTP/1.1 100 Continue\r\n\r\n")
	} else {
		fmt.Fprint(conn, "HTTP/1.0 200 OK\r\n\r\n")
	}
	limited.N = math.MaxInt64
	conn.SetDeadline(time.Time{})
	var body io.Reader = r
	if strings.EqualFold(header.Get("Transfer-Encoding"), "chunked") {
		body = httputil.NewChunkedReader(r)
	}
	ctx, f, done := a.hub.goLive(st.ID)
	defer done()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	log.Printf("live: station %d on air", st.ID)
	err = a.hub.channel(st.ID).relay(f, &patientReader{conn, body}, func(time.Duration) error { return nil })
	log.Printf("live: station %d off air: %v", st.ID, err)
}

// patientReader gives up on a connection that stays silent too long.
type patientReader struct {
	conn net.Conn
	r    io.Reader
}

func (p *patientReader) Read(b []byte) (int, error) {
	p.conn.SetReadDeadline(time.Now().Add(liveSilence))
	return p.r.Read(b)
}

// stationForSource checks a broadcasting app's mount point and password.
func (a *App) stationForSource(mount string, header textproto.MIMEHeader) (*Station, error) {
	user, password, ok := (&http.Request{Header: http.Header(header)}).BasicAuth()
	id, err := strconv.ParseInt(strings.TrimPrefix("/"+strings.TrimLeft(mount, "/"), mountPrefix), 10, 64)
	if !ok || err != nil || user != sourceUser {
		return nil, errNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := a.store.station(ctx, id)
	if err != nil {
		return nil, err
	}
	if !st.Hosted || st.StreamKey == "" || subtle.ConstantTimeCompare([]byte(password), []byte(st.StreamKey)) != 1 {
		return nil, errNotFound
	}
	return st, nil
}
