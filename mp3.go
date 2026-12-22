package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"time"
	"unicode/utf16"
)

// Format is what must stay the same within one stream: browsers stop playing
// when it changes halfway.
type Format struct {
	SampleRate int
	Mono       bool
}

// Frame is one MP3 frame, some 26 milliseconds of sound that can be sent on its own.
type Frame struct {
	Data     []byte // valid until the next call to Next
	Format   Format
	Duration time.Duration
}

type frameHeader struct {
	size, samples int
	format        Format
}

var (
	bitrates1   = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	bitrates2   = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	sampleRates = [4]int{44100, 48000, 32000, 0}
)

// parseHeader reads the 4 bytes that start every MPEG audio layer III frame.
func parseHeader(b []byte) (h frameHeader, ok bool) {
	if b[0] != 0xff || b[1]&0xe0 != 0xe0 || b[1]>>1&3 != 1 {
		return h, false
	}
	version := b[1] >> 3 & 3 // 3 is MPEG 1, 2 is MPEG 2, 0 is MPEG 2.5
	rate := sampleRates[b[2]>>2&3]
	kbps := bitrates1[b[2]>>4]
	h.samples = 1152
	switch version {
	case 1:
		return h, false
	case 2:
		rate /= 2
	case 0:
		rate /= 4
	}
	if version != 3 {
		kbps = bitrates2[b[2]>>4]
		h.samples = 576
	}
	if kbps == 0 || rate == 0 {
		return h, false
	}
	h.size = h.samples/8*kbps*1000/rate + int(b[2]>>1&1)
	h.format = Format{SampleRate: rate, Mono: b[3]>>6 == 3}
	return h, true
}

// FrameReader splits a stream into MP3 frames, skipping tags and damage.
type FrameReader struct {
	r       *bufio.Reader
	buf     []byte
	locked  bool // the last frame ended where a new one should start
	Skipped int  // bytes that were neither frames nor tags
}

func newFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: bufio.NewReaderSize(r, 8192)}
}

func (f *FrameReader) Next() (Frame, error) {
	for {
		b, err := f.r.Peek(4)
		if err != nil {
			return Frame{}, err
		}
		if !f.locked || b[0] != 0xff {
			if size, ok := f.tagSize(); ok {
				if _, err := f.r.Discard(size); err != nil {
					return Frame{}, err
				}
				continue
			}
		}
		h, ok := parseHeader(b)
		if ok && !f.locked {
			// Any two bytes can look like a header: ask for a second one in the right place.
			if next, err := f.r.Peek(h.size + 4); err == nil {
				var h2 frameHeader
				h2, ok = parseHeader(next[h.size:])
				ok = ok && h2.format.SampleRate == h.format.SampleRate
			}
		}
		if !ok {
			f.locked = false
			f.Skipped++
			f.r.Discard(1)
			continue
		}
		f.buf = append(f.buf[:0], make([]byte, h.size)...)
		if _, err := io.ReadFull(f.r, f.buf); err != nil {
			return Frame{}, err
		}
		f.locked = true
		if isInfoFrame(f.buf) {
			continue
		}
		return Frame{f.buf, h.format, time.Duration(h.samples) * time.Second / time.Duration(h.format.SampleRate)}, nil
	}
}

func (f *FrameReader) tagSize() (int, bool) {
	if b, err := f.r.Peek(10); err == nil && string(b[:3]) == "ID3" {
		return 10 + syncsafe(b[6:10]), true
	}
	if b, err := f.r.Peek(3); err == nil && string(b) == "TAG" {
		return 128, true
	}
	return 0, false
}

func syncsafe(b []byte) int {
	return int(b[0]&0x7f)<<21 | int(b[1]&0x7f)<<14 | int(b[2]&0x7f)<<7 | int(b[3]&0x7f)
}

// isInfoFrame spots the silent first frame in which encoders store a file's
// length. In a stream it would make players expect the end.
func isInfoFrame(b []byte) bool {
	head := b[:min(len(b), 64)]
	return bytes.Contains(head, []byte("Xing")) || bytes.Contains(head, []byte("Info")) || bytes.Contains(head, []byte("VBRI"))
}

var errNotMP3 = errors.New("not an MP3 file")

// measureMP3 returns how long a file plays, or errNotMP3.
func measureMP3(r io.Reader) (time.Duration, error) {
	fr := newFrameReader(r)
	var total time.Duration
	size := 0
	for {
		f, err := fr.Next()
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return 0, err
		}
		total += f.Duration
		size += len(f.Data)
	}
	if total < time.Second || fr.Skipped > size {
		return 0, errNotMP3
	}
	return total, nil
}

// readTitle returns "Artist - Title" from a file's ID3v2.3 or 2.4 tag, or "".
func readTitle(r io.Reader) string {
	head := make([]byte, 10)
	if _, err := io.ReadFull(r, head); err != nil || string(head[:3]) != "ID3" || (head[3] != 3 && head[3] != 4) || head[5]&0x40 != 0 {
		return ""
	}
	tag := make([]byte, min(syncsafe(head[6:10]), 1<<20)) // text comes before pictures
	n, _ := io.ReadFull(r, tag)
	tag = tag[:n]
	var artist, title string
	for len(tag) > 10 && tag[0] != 0 {
		size := int(binary.BigEndian.Uint32(tag[4:8]))
		if head[3] == 4 {
			size = syncsafe(tag[4:8])
		}
		if size <= 0 || size > len(tag)-10 {
			break
		}
		switch body := tag[10 : 10+size]; string(tag[:4]) {
		case "TIT2":
			title = tagText(body)
		case "TPE1":
			artist = tagText(body)
		}
		tag = tag[10+size:]
	}
	if artist != "" && title != "" {
		return artist + " - " + title
	}
	return title
}

func tagText(b []byte) string {
	encoding, b := b[0], b[1:]
	var s string
	switch encoding {
	case 0:
		runes := make([]rune, len(b)) // Latin-1 bytes are Unicode code points
		for i, c := range b {
			runes[i] = rune(c)
		}
		s = string(runes)
	case 1, 2:
		order := binary.ByteOrder(binary.BigEndian)
		if len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe {
			order = binary.LittleEndian
		}
		units := make([]uint16, len(b)/2)
		for i := range units {
			units[i] = order.Uint16(b[2*i:])
		}
		s = strings.TrimPrefix(string(utf16.Decode(units)), "\ufeff")
	default:
		s = string(b)
	}
	s, _, _ = strings.Cut(s, "\x00")
	return cleanTitle(s)
}

// cleanTitle makes text from tags, file names and broadcasting apps fit to show.
func cleanTitle(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}
