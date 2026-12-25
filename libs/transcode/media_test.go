package transcode

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/blobs/images"
)

func TestSteps_FitTheSourceAndNeverEnlarge(t *testing.T) {
	for _, c := range []struct {
		w, h int
		want string
	}{
		{1920, 1080, "144p=256x144 240p=426x240 360p=640x360 720p=1280x720"},
		{1080, 1920, "144p=144x256 240p=240x426 360p=360x640 720p=720x1280"},
		{1280, 720, "144p=256x144 240p=426x240 360p=640x360 720p=1280x720"},
		{854, 480, "144p=256x144 240p=426x240 360p=640x360"},
		{640, 480, "144p=192x144 240p=320x240 360p=480x360"},
		{3440, 1440, "144p=256x108 240p=426x178 360p=640x268 720p=1280x536"}, // wider than 16:9: bounded by its width
		{101, 75, "75p=100x74"}, // smaller than the smallest
		{1, 1, "1p=2x2"},        // H.264 has no odd sizes
		{4000, 2, "144p=256x2 240p=426x2 360p=640x2 720p=1280x2"},
	} {
		var got []string
		for _, s := range steps(c.w, c.h) {
			got = append(got, fmt.Sprintf("%s=%dx%d", s.name, s.w, s.h))
			if (s.w > c.w || s.h > c.h) && c.w > 1 {
				t.Errorf("%dx%d enlarged to %dx%d", c.w, c.h, s.w, s.h)
			}
		}
		if g := strings.Join(got, " "); g != c.want {
			t.Errorf("%dx%d: %s, want %s", c.w, c.h, g, c.want)
		}
	}
}

func TestVideo_BecomesALadderWithSoundAlone(t *testing.T) {
	src := sample(t, "854x480", "25")
	if !bytes.Contains(src, []byte("6.5244")) {
		t.Fatal("the sample has no location to lose")
	}
	b := newBench(t)
	b.put("ws/b/media/other", []byte("not yours"))
	j := b.work(b.submit(KindVideo, src))
	if j.Status != StatusDone || j.Progress != 100 || j.Tries != 1 || j.FailureCode != "" {
		t.Fatalf("%+v", j)
	}
	r, err := j.Results()
	if err != nil {
		t.Fatal(err)
	}
	if r.Width != 854 || r.Height != 480 || math.Abs(r.Duration-7) > 0.3 || r.Playlist != j.Root()+"/1/master.m3u8" {
		t.Fatalf("%+v", r)
	}
	var names []string
	for _, x := range r.Renditions {
		names = append(names, x.Name)
		if x.Bytes == 0 || x.Bandwidth == 0 {
			t.Errorf("%+v", x)
		}
	}
	if fmt.Sprint(names) != "[144p 240p 360p audio]" {
		t.Fatalf("renditions %v", names)
	}
	master := string(b.get(r.Playlist))
	t.Log(master)
	for _, want := range []string{"RESOLUTION=426x240", `CODECS="avc1.4d401f,mp4a.40.2",AUDIO="audio"`, `URI="audio/index.m3u8"`, `,CODECS="mp4a.40.2",AUDIO="audio"` + "\naudio/index.m3u8"} {
		if !strings.Contains(master, want) {
			t.Errorf("the master playlist lacks %s", want)
		}
	}

	// Everything the job wrote is under its own folder, and counted.
	var total int64
	for _, k := range b.bucket.Keys() {
		switch {
		case strings.HasPrefix(k, r.Prefix+"/"):
			data := b.get(k)
			total += int64(len(data))
			if bytes.Contains(data, []byte("6.5244")) || bytes.Contains(data, []byte("Private title")) {
				t.Errorf("%s keeps the source's metadata", k)
			}
		case k == "ws/a/up/source" || k == "ws/b/media/other":
		default:
			t.Errorf("unexpected object %s", k)
		}
	}
	if total != r.Bytes {
		t.Errorf("%d bytes written, %d reported", total, r.Bytes)
	}

	// A player can play it: download the folder and let ffprobe read the playlists.
	dir := t.TempDir()
	for _, k := range b.written(j) {
		p := filepath.Join(dir, filepath.FromSlash(k))
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, b.get(j.Root()+"/"+k), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := show(t, dir+"/1/master.m3u8", "stream=codec_name,profile,level"); !strings.Contains(got, "h264,Main,31") || !strings.Contains(got, "aac,LC") {
		t.Errorf("master: %s", got)
	}
	if got := first(show(t, dir+"/1/240p/index.m3u8", "stream=codec_name,width,height")); got != "h264,426,240" {
		t.Errorf("240p: %s", got)
	}
	if got := first(show(t, dir+"/1/audio/index.m3u8", "stream=codec_type")); got != "audio" {
		t.Errorf("audio: %s", got)
	}
	// Renditions cut at the same moments, so a player can switch between them.
	if a, c := string(b.get(r.Prefix+"/144p/index.m3u8")), string(b.get(r.Prefix+"/360p/index.m3u8")); a != c {
		t.Errorf("segments differ:\n%s\n%s", a, c)
	}
	if ev := b.events(); fmt.Sprint(ev) != "[transcode.completed]" {
		t.Errorf("events %v", ev)
	}
}

// first is what show says of the first stream (ffprobe lists a playlist's twice).
func first(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return strings.Trim(s, ",")
}

func show(t *testing.T, path, entries string) string {
	t.Helper()
	o, err := exec.Command("ffprobe", "-v", "error", "-allowed_extensions", "ALL", "-show_entries", entries, "-of", "csv=p=0", path).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", path, err, o)
	}
	return strings.TrimSpace(string(o))
}

func TestVideo_FromAPhoneHeldUpright(t *testing.T) {
	needTools(t, "ffmpeg")
	flat := filepath.Join(t.TempDir(), "flat.mp4")
	if err := os.WriteFile(flat, ffmpeg(t, "x.mp4", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=60:duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := ffmpeg(t, "turned.mp4", "-display_rotation", "90", "-i", flat, "-c", "copy")
	b := newBench(t)
	j := b.run(b.submit(KindVideo, src))
	if j.Status != StatusDone {
		t.Fatalf("%+v", j)
	}
	r, _ := j.Results()
	if r.Width != 360 || r.Height != 640 || len(r.Renditions) != 3 { // no sound, so no audio rendition
		t.Fatalf("%+v", r)
	}
	p := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(p, append(b.get(r.Prefix+"/240p/init.mp4"), b.get(r.Prefix+"/240p/seg_00000.m4s")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := first(show(t, p, "stream=width,height,avg_frame_rate")); got != "240,426,30/1" {
		t.Fatalf("%s", got)
	}
	if m := string(b.get(r.Playlist)); strings.Contains(m, "audio") {
		t.Fatalf("a silent video's playlist names a sound:\n%s", m)
	}
}

func TestAudio_BecomesAACAndOpus(t *testing.T) {
	src := ffmpeg(t, "in.mp3", "-f", "lavfi", "-i", "sine=frequency=440:duration=5", "-metadata", "title=Private title")
	b := newBench(t)
	j := b.run(b.submit(KindAudio, src))
	r, err := j.Results()
	if err != nil {
		t.Fatalf("%+v", j)
	}
	if len(r.Renditions) != 2 || math.Abs(r.Duration-5) > 0.2 {
		t.Fatalf("%+v", r)
	}
	for i, want := range []string{"aac,1", "opus,1"} {
		p := filepath.Join(t.TempDir(), "x")
		data := b.get(r.Renditions[i].Key)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := first(show(t, p, "stream=codec_name,channels")); got != want {
			t.Errorf("%s: %s", r.Renditions[i].Name, got)
		}
		if bytes.Contains(data, []byte("Private title")) {
			t.Errorf("%s keeps the title", r.Renditions[i].Name)
		}
	}
	// A picture is not a sound, and a sound is not a film.
	if j := b.run(b.submit(KindVideo, src)); j.Status != StatusFailed || j.FailureCode != FailUnsupported {
		t.Fatalf("%+v", j)
	}
}

func TestImage_BecomesVariants(t *testing.T) {
	needTools(t, "cwebp", "avifenc")
	src := ffmpeg(t, "in.png", "-f", "lavfi", "-i", "testsrc2=size=700x350:rate=1:duration=1", "-frames:v", "1")
	b := newBench(t)
	j := b.run(b.submit(KindImage, src))
	r, err := j.Results()
	if err != nil {
		t.Fatalf("%+v", j)
	}
	// 320 and 640 wide and a thumbnail, twice; 700 is too close to 640 to be worth another.
	if r.Images == nil || len(r.Images.Variants) != 6 || r.Width != 700 {
		t.Fatalf("%+v", r)
	}
	for _, v := range r.Images.Variants {
		if int64(len(b.get(v.Key))) != v.Size {
			t.Errorf("%+v", v)
		}
	}
	if s := r.Images.Srcset(images.AVIF, func(v images.Variant) string { return v.Key }); !strings.Contains(s, r.Prefix+"/320.avif 320w") {
		t.Errorf("%s", s)
	}
}

func TestImage_AnEncodersTroubleIsTriedAgain(t *testing.T) {
	needTools(t, "avifenc")
	b := newBench(t)
	b.Tools.CWebP = program(t, "echo out of memory >&2; exit 1")
	j := b.submit(KindImage, ffmpeg(t, "in.png", "-f", "lavfi", "-i", "color=red:size=20x20:duration=1:rate=1", "-frames:v", "1"))
	if _, err := b.Run(t.Context(), j.ID); err == nil || b.reload(j).Status != StatusQueued {
		t.Fatalf("%v %+v", err, b.reload(j))
	}
}

// Uploads that try to make ffmpeg read something else: this machine's files, or
// an address only the server can reach.
func TestVideo_CannotReachOtherFilesOrTheNetwork(t *testing.T) {
	needTools(t, "ffmpeg", "ffprobe")
	var hits atomic.Int32
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer inside.Close()
	secret := filepath.Join(t.TempDir(), "secret.mp4")
	if err := os.WriteFile(secret, sample(t, "320x240", "10"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := newBench(t)
	for name, body := range map[string]string{
		"hls playlist of a local file": "#EXTM3U\n#EXT-X-TARGETDURATION:7\n#EXTINF:7,\nfile://" + secret + "\n#EXT-X-ENDLIST\n",
		"hls playlist of an address":   "#EXTM3U\n#EXT-X-TARGETDURATION:7\n#EXTINF:7,\n" + inside.URL + "/x.ts\n#EXT-X-ENDLIST\n",
		"concat script":                "ffconcat version 1.0\nfile '" + secret + "'\n",
		"dash manifest":                `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period><AdaptationSet><Representation><BaseURL>` + inside.URL + `/x.mp4</BaseURL></Representation></AdaptationSet></Period></MPD>`,
		"sdp":                          "v=0\no=- 0 0 IN IP4 127.0.0.1\ns=x\nc=IN IP4 127.0.0.1\nt=0 0\nm=video 5004 RTP/AVP 96\na=rtpmap:96 H264/90000\n",
		"text":                         "just words",
	} {
		t.Run(name, func(t *testing.T) {
			b.t = t
			b.wantFailed(b.run(b.submit(KindVideo, []byte(body))), FailUnsupported)
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests were made", hits.Load())
	}
}

func TestVideo_LimitsAndDamage(t *testing.T) {
	src := sample(t, "320x240", "10")
	b := newBench(t)

	b.Limits = Limits{Duration: 3 * time.Second}
	b.wantFailed(b.run(b.submit(KindVideo, src)), FailTooLong)
	b.Limits = Limits{Source: map[Kind]int64{KindVideo: 1000}}
	b.wantFailed(b.run(b.submit(KindVideo, src)), FailTooLarge)
	b.Limits = Limits{Pixels: 1000}
	b.wantFailed(b.run(b.submit(KindVideo, src)), FailTooLarge)
	b.Limits = Limits{Output: 20_000}
	b.wantFailed(b.run(b.submit(KindVideo, src)), FailTooLarge)
	b.Limits = Limits{}
	b.wantFailed(b.run(b.submit(KindVideo, src[:len(src)/3])), FailUnsupported) // its index is at the end
	b.wantFailed(b.run(b.submit(KindVideo, nil)), FailDamaged)

	b.Limits = Limits{Time: map[Kind]time.Duration{KindVideo: time.Second}}
	b.Tools.FFmpeg = program(t, "sleep 20")
	b.wantFailed(b.run(b.submit(KindVideo, src)), FailTimeout)
}
