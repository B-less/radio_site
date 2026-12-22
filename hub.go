package main

import (
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

const (
	chunkSize   = 2048             // how much sound goes out at once, about an eighth of a second
	burstSize   = 96 << 10         // recent sound that new listeners get at once, so playing starts quickly
	queueChunks = 160              // how far a slow listener may fall behind before being dropped
	djLead      = 4 * time.Second  // how far ahead of time Auto DJ sends
	djIdle      = 30 * time.Second // Auto DJ stops when nobody has listened for this long
)

// Hub holds the stations that this server broadcasts itself. Each has one
// channel, fed by a live show or, between shows, by Auto DJ. It lives in
// memory, so a site must run as a single process.
type Hub struct {
	store    *Store
	ctx      context.Context
	stop     context.CancelFunc
	mu       sync.Mutex
	channels map[int64]*channel
}

// feed is whoever is filling a channel at the moment.
type feed struct {
	live   bool
	cancel context.CancelFunc
}

type channel struct {
	hub       *Hub
	id        int64
	mu        sync.Mutex
	feed      *feed
	title     string
	format    Format
	burst     [][]byte
	burstLen  int
	listeners map[chan []byte]bool
	lastHeard time.Time // when somebody last listened
	recent    []int64   // tracks Auto DJ played lately, newest last
}

func newHub(store *Store) *Hub {
	ctx, stop := context.WithCancel(context.Background())
	return &Hub{store: store, ctx: ctx, stop: stop, channels: map[int64]*channel{}}
}

func (h *Hub) channel(id int64) *channel {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.channels[id]
	if c == nil {
		c = &channel{hub: h, id: id, listeners: map[chan []byte]bool{}}
		h.channels[id] = c
	}
	return c
}

// close ends every stream, for shutdown.
func (h *Hub) close() {
	h.stop()
	h.mu.Lock()
	ids := make([]int64, 0, len(h.channels))
	for id := range h.channels {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.silence(id)
	}
}

// silence cuts off a station's live show, Auto DJ and listeners.
func (h *Hub) silence(id int64) {
	c := h.channel(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.feed != nil {
		c.feed.cancel()
	}
	c.setFeed(nil)
	c.dropListeners()
}

func (h *Hub) isLive(id int64) bool {
	live, _ := h.nowPlaying(id)
	return live
}

func (h *Hub) nowPlaying(id int64) (live bool, title string) {
	c := h.channel(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.feed != nil && c.feed.live, c.title
}

func (h *Hub) setTitle(id int64, title string) {
	c := h.channel(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.feed != nil && c.feed.live {
		c.title = cleanTitle(title)
	}
}

// listen returns a queue of sound, which closes when the station goes silent,
// and a function to call when done with it.
func (h *Hub) listen(id int64) (<-chan []byte, func()) {
	c := h.channel(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	queue := make(chan []byte, queueChunks)
	if h.ctx.Err() != nil {
		close(queue)
		return queue, func() {}
	}
	for _, chunk := range c.burst {
		queue <- chunk // never more than burstSize/chunkSize of them, which fits
	}
	c.listeners[queue] = true
	c.lastHeard = time.Now()
	if c.feed == nil {
		c.startAutoDJ()
	}
	return queue, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.listeners[queue] {
			c.lastHeard = time.Now()
			delete(c.listeners, queue)
		}
	}
}

// goLive hands the channel to a live show until the returned function is
// called. It replaces a show already on, as an app that lost its connection
// comes back before we notice. The context ends if this show is replaced.
func (h *Hub) goLive(id int64) (context.Context, *feed, func()) {
	c := h.channel(id)
	ctx, cancel := context.WithCancel(h.ctx)
	f := &feed{live: true, cancel: cancel}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.feed != nil {
		c.feed.cancel()
	}
	c.setFeed(f)
	return ctx, f, func() {
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.feed != f {
			return
		}
		c.setFeed(nil)
		if len(c.listeners) > 0 {
			c.startAutoDJ()
		}
	}
}

// The methods below, up to publish, need c.mu held.

func (c *channel) setFeed(f *feed) {
	c.feed, c.title, c.burst, c.burstLen = f, "", nil, 0
}

func (c *channel) dropListeners() {
	for queue := range c.listeners {
		close(queue)
	}
	clear(c.listeners)
}

func (c *channel) startAutoDJ() {
	ctx, cancel := context.WithCancel(c.hub.ctx)
	f := &feed{cancel: cancel}
	c.setFeed(f)
	go c.autoDJ(ctx, f)
}

// publish sends sound to everyone listening. It reports false once f no longer
// has the channel. The chunk must not be changed afterwards.
func (c *channel) publish(f *feed, format Format, chunk []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.feed != f {
		return false
	}
	now := time.Now()
	if len(c.listeners) > 0 {
		c.lastHeard = now
	} else if !f.live && now.Sub(c.lastHeard) > djIdle {
		f.cancel()
		c.setFeed(nil)
		return false
	}
	if format != c.format {
		// Players can't follow a change of format. Ours reconnects when cut off.
		if c.format != (Format{}) {
			c.dropListeners()
		}
		c.format, c.burst, c.burstLen = format, nil, 0
	}
	c.burst = append(c.burst, chunk)
	c.burstLen += len(chunk)
	for c.burstLen > burstSize {
		c.burstLen -= len(c.burst[0])
		c.burst = c.burst[1:]
	}
	for queue := range c.listeners {
		select {
		case queue <- chunk:
		default:
			delete(c.listeners, queue)
			close(queue)
		}
	}
	return true
}

// relay publishes MP3 from r until it ends, in chunks. After each chunk it calls
// pace with how much sound has gone out since relay began.
func (c *channel) relay(f *feed, r io.Reader, pace func(time.Duration) error) error {
	frames := newFrameReader(r)
	var chunk []byte
	var format Format
	var played time.Duration
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		if !c.publish(f, format, chunk) {
			return context.Canceled
		}
		chunk = nil
		return pace(played)
	}
	for {
		frame, err := frames.Next()
		if err != nil {
			return errors.Join(flush(), err)
		}
		if frame.Format != format {
			if err := flush(); err != nil {
				return err
			}
			format = frame.Format
		}
		chunk = append(chunk, frame.Data...)
		played += frame.Duration
		if len(chunk) >= chunkSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
}

// autoDJ plays the station's tracks in real time until something else takes the
// channel, nobody listens any more, or there are no tracks.
func (c *channel) autoDJ(ctx context.Context, f *feed) {
	clock := time.Now().Add(-djLead) // when the first sound was due
	for ctx.Err() == nil {
		track, err := c.nextTrack(ctx)
		if err != nil || track == nil {
			if err != nil && ctx.Err() == nil {
				log.Printf("auto DJ for station %d: %v", c.id, err)
			}
			c.mu.Lock()
			if c.feed == f {
				f.cancel()
				c.setFeed(nil)
				c.dropListeners()
			}
			c.mu.Unlock()
			return
		}
		c.mu.Lock()
		if c.feed == f {
			c.title = track.Title
		}
		c.mu.Unlock()

		var played time.Duration
		err = c.relay(f, &trackReader{ctx: ctx, store: c.hub.store, id: track.ID}, func(d time.Duration) error {
			played = d
			wait := time.Until(clock.Add(played))
			if wait < -10*time.Second {
				clock = clock.Add(-wait) // the computer slept: carry on from now
			}
			return sleep(ctx, wait)
		})
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && ctx.Err() == nil {
			log.Printf("auto DJ for station %d, track %d: %v", c.id, track.ID, err)
		}
		clock = clock.Add(played)
		if played == 0 && sleep(ctx, time.Second) != nil { // a track deleted just now, or damaged
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// nextTrack picks what follows the last track: the next in the list or, when
// shuffling, any that hasn't been on lately. It returns nil if there are none.
func (c *channel) nextTrack(ctx context.Context) (*Track, error) {
	st, err := c.hub.store.station(ctx, c.id)
	if err != nil {
		return nil, err
	}
	tracks, err := c.hub.store.tracks(ctx, c.id)
	if err != nil || len(tracks) == 0 {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := tracks[0]
	if st.Shuffle {
		c.recent = c.recent[max(0, len(c.recent)-len(tracks)/2):]
		fresh := slices.DeleteFunc(slices.Clone(tracks), func(t *Track) bool { return slices.Contains(c.recent, t.ID) })
		next = fresh[rand.IntN(len(fresh))]
	} else if len(c.recent) > 0 {
		last := c.recent[len(c.recent)-1]
		if i := slices.IndexFunc(tracks, func(t *Track) bool { return t.ID == last }); i >= 0 {
			next = tracks[(i+1)%len(tracks)]
		}
	}
	c.recent = append(c.recent, next.ID)
	if len(c.recent) > 500 {
		c.recent = slices.Clone(c.recent[250:])
	}
	return next, nil
}

// trackReader reads a track from the database a piece at a time.
type trackReader struct {
	ctx   context.Context
	store *Store
	id    int64
	seq   int
	rest  []byte
}

func (t *trackReader) Read(p []byte) (int, error) {
	if len(t.rest) == 0 {
		piece, err := t.store.trackPiece(t.ctx, t.id, t.seq)
		if errors.Is(err, errNotFound) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		t.rest = piece
		t.seq++
	}
	n := copy(p, t.rest)
	t.rest = t.rest[n:]
	return n, nil
}
