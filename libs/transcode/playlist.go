package transcode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (t *task) mkdir(name string) error { return os.Mkdir(filepath.Join(t.out, name), 0o700) }

func (t *task) write(name, body string) error {
	return os.WriteFile(filepath.Join(t.out, name), []byte(body), 0o600)
}

func (t *task) size(rel string) (int64, error) {
	i, err := os.Stat(filepath.Join(t.out, filepath.FromSlash(rel)))
	if err != nil {
		return 0, err
	}
	return i.Size(), nil
}

// track is one rendition as it came out.
type track struct {
	name          string
	w, h          int
	duration      float64
	bytes         int64
	average, peak int // bits per second
}

// track measures a rendition from its playlist and segments, so the master
// playlist states what a connection really has to carry.
func (t *task) track(name string) (track, error) {
	k := track{name: name}
	b, err := os.ReadFile(filepath.Join(t.out, name, "index.m3u8"))
	if errors.Is(err, os.ErrNotExist) {
		return k, damaged(errors.New("no " + name + " playlist came out"))
	}
	if err != nil {
		return k, err
	}
	var secs float64
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "#EXTINF:"); ok {
			v, _, _ = strings.Cut(v, ",")
			secs = number(v)
			continue
		}
		if l == "" || l[0] == '#' {
			continue
		}
		n, err := t.size(name + "/" + l)
		if err != nil {
			return k, err
		}
		k.bytes += n
		k.duration += secs
		// A short last segment says little about the rate it needs.
		if secs >= segmentSeconds/2 || k.peak == 0 {
			k.peak = max(k.peak, int(float64(n)*8/max(secs, 0.1)))
		}
	}
	if k.duration <= 0 {
		return k, damaged(errors.New("the " + name + " rendition is empty"))
	}
	k.average = int(float64(k.bytes) * 8 / k.duration)
	k.peak = max(k.peak, k.average)
	if init, err := t.size(name + "/init.mp4"); err == nil {
		k.bytes += init
	}
	return k, nil
}

// master lists the renditions, smallest first (a player starts with the first
// it is given), and the sound alone last.
func master(video []track, sound *track, channels int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	codecs, group := videoCodec, ""
	var average, peak int
	if sound != nil {
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"Audio\",DEFAULT=YES,AUTOSELECT=YES,CHANNELS=\"%d\",URI=\"audio/index.m3u8\"\n", channels)
		codecs, group = videoCodec+","+audioCodec, ",AUDIO=\"audio\""
		average, peak = sound.average, sound.peak
	}
	for _, v := range video {
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS=\"%s\"%s\n%s/index.m3u8\n",
			v.peak+peak, v.average+average, v.w, v.h, codecs, group, v.name)
	}
	if sound != nil {
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,CODECS=\"%s\"%s\naudio/index.m3u8\n", peak, average, audioCodec, group)
	}
	return b.String()
}
