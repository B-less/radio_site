package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	checkEvery   = 5 * time.Minute
	checkTimeout = 8 * time.Second
	// A station is off air after this many failed checks in a row, so that one
	// hiccup doesn't raise an alarm.
	offAirAfter = 2
)

// StreamResult is the verdict on a stream address, in words for its owner.
type StreamResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

var errPrivate = errors.New("address is not on the public internet")

const (
	msgLocal   = "This address only works on your own computer or network. Use the public address from your streaming service."
	msgFull    = "Enter the full stream address, starting with https:// or http://."
	msgNothing = "Nothing answered at this address. Check that it's right and that you're broadcasting."
)

// StreamChecker opens stream addresses to see whether they send audio. Members
// choose the addresses, so unless allowPrivate is set it refuses to connect to
// anything that isn't on the public internet, such as this server's own network.
type StreamChecker struct {
	client       *http.Client
	allowPrivate bool
}

func newStreamChecker(allowPrivate bool) *StreamChecker {
	dialer := &net.Dialer{Timeout: checkTimeout}
	if !allowPrivate {
		// Control sees the address after DNS, and again for every redirect.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !isPublic(ap.Addr()) {
				return errPrivate
			}
			return nil
		}
	}
	return &StreamChecker{
		allowPrivate: allowPrivate,
		client: &http.Client{
			Timeout:   checkTimeout,
			Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: checkTimeout},
		},
	}
}

var reserved = func() (out []netip.Prefix) {
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2002::/16"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// addressError spots addresses that can't work without connecting to them.
func (c *StreamChecker) addressError(address string) string {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || len(address) > 500 {
		return msgFull
	}
	if c.allowPrivate {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	ip, err := netip.ParseAddr(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || (err == nil && !isPublic(ip)) {
		return msgLocal
	}
	return ""
}

func (c *StreamChecker) check(ctx context.Context, address string) StreamResult {
	if msg := c.addressError(address); msg != "" {
		return StreamResult{Message: msg}
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return StreamResult{Message: msgFull}
	}
	req.Header.Set("User-Agent", "radio-site-stream-check")
	res, err := c.client.Do(req)
	if errors.Is(err, errPrivate) {
		return StreamResult{Message: msgLocal}
	}
	if err != nil {
		return StreamResult{Message: msgNothing}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return StreamResult{Message: "The address answered, but not with a stream (" + res.Status + "). Check that you're broadcasting."}
	}
	head := make([]byte, 512)
	n, err := io.ReadAtLeast(res.Body, head, 1)
	if err != nil {
		return StreamResult{Message: "The address answered but sent no sound. Check that you're broadcasting."}
	}
	kind, _, _ := strings.Cut(strings.ToLower(res.Header.Get("Content-Type")), ";")
	kind = strings.TrimSpace(kind)
	switch {
	case strings.Contains(kind, "mpegurl") || strings.Contains(kind, "scpls"):
		if !strings.Contains(string(head[:n]), "#EXT-X-") { // HLS, which many browsers play
			return StreamResult{Message: "This is a playlist file. Open it in a text editor and use the address inside."}
		}
	case strings.HasPrefix(kind, "audio/"), kind == "application/ogg", kind == "application/octet-stream":
	case kind == "text/html":
		return StreamResult{Message: "This is a web page, not a stream. Look for the direct audio link in your streaming service."}
	default:
		return StreamResult{Message: "This address doesn't send audio. Look for the direct audio link in your streaming service."}
	}
	if strings.HasPrefix(strings.ToLower(address), "http://") {
		return StreamResult{OK: true, Message: "The stream works, but some browsers block http:// addresses. Ask your streaming service for one that starts with https://."}
	}
	return StreamResult{OK: true, Message: "The stream works. Listeners can hear it."}
}

// checkStation checks one station's stream and records the result.
func (a *App) checkStation(ctx context.Context, st *Station) {
	if st.Hosted {
		return // we know whether our own streams run
	}
	ok := a.check(ctx, st.StreamURL).OK
	if ctx.Err() != nil {
		return // shutting down: a cancelled check says nothing about the stream
	}
	if err := a.store.recordCheck(ctx, st.ID, st.StreamURL, ok); err != nil {
		log.Printf("record check of station %d: %v", st.ID, err)
	}
}

// watchStreams checks every station now and then every few minutes, until ctx ends.
func (a *App) watchStreams(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		stations, err := a.store.stations(ctx, 0, "")
		if err != nil && ctx.Err() == nil {
			log.Printf("check streams: %v", err)
		}
		var wg sync.WaitGroup
		slots := make(chan struct{}, 8)
		for _, st := range stations {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				a.checkStation(ctx, st)
			})
		}
		wg.Wait()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
