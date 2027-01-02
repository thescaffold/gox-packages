package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

// containers ffmpeg may open. What is not here matters more: playlists and
// scripts (hls, dash, concat, sdp...), which name other files and addresses for
// ffmpeg to read. With the protocol list they are why a crafted upload cannot
// put this machine's files, or an internal service's answer, in its output.
const containers = "mov,matroska,webm,avi,flv,mpeg,mpegts,mpegvideo,asf,ogg,wav,mp3,flac,aac,aiff,amr,caf,3gp"

// codecs a stream may use, by ffprobe's name.
var codecs = map[string]bool{
	"h264": true, "hevc": true, "vp8": true, "vp9": true, "av1": true, "mpeg4": true, "mpeg2video": true, "mpeg1video": true,
	"h263": true, "msmpeg4v3": true, "msmpeg4v2": true, "wmv1": true, "wmv2": true, "wmv3": true, "vc1": true, "flv1": true, "mjpeg": true, "theora": true, "prores": true,
	"aac": true, "mp3": true, "mp2": true, "opus": true, "vorbis": true, "flac": true, "alac": true, "ac3": true, "eac3": true,
	"amr_nb": true, "amr_wb": true, "wmav1": true, "wmav2": true, "speex": true, "adpcm_ms": true, "adpcm_ima_wav": true, "adpcm_ima_qt": true,
	"pcm_s16le": true, "pcm_s16be": true, "pcm_s24le": true, "pcm_s24be": true, "pcm_s32le": true, "pcm_s32be": true,
	"pcm_f32le": true, "pcm_f32be": true, "pcm_f64le": true, "pcm_u8": true, "pcm_s8": true, "pcm_alaw": true, "pcm_mulaw": true,
}

// media is what matters of a recording.
type media struct {
	duration float64 // seconds; 0 when the file does not say
	video    int     // stream index, -1 without one
	audio    int
	width    int // as shown: turned and with square pixels
	height   int
	fps      float64
	channels int
}

type probeOutput struct {
	Streams []struct {
		Index        int    `json:"index"`
		Type         string `json:"codec_type"`
		Codec        string `json:"codec_name"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		SampleAspect string `json:"sample_aspect_ratio"`
		FrameRate    string `json:"avg_frame_rate"`
		Channels     int    `json:"channels"`
		Duration     string `json:"duration"`
		Disposition  struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
		SideData []struct {
			Rotation float64 `json:"rotation"`
		} `json:"side_data_list"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func (t *task) probe(ctx context.Context) (media, error) {
	m := media{video: -1, audio: -1}
	var out strings.Builder
	err := tool.Run(ctx, tool.Cmd{
		Path: pick(t.w.Tools.FFprobe, "ffprobe"),
		Args: []string{"-v", "error", "-hide_banner", "-protocol_whitelist", "file", "-format_whitelist", containers,
			// Only these fields: titles and other text in the file stay out.
			"-show_entries", "format=duration:stream=index,codec_type,codec_name,width,height,sample_aspect_ratio,avg_frame_rate,channels,duration:stream_disposition=attached_pic:stream_side_data=rotation",
			"-of", "json", "file:" + t.in},
		Flags: []string{"-v", "-hide_banner", "-protocol_whitelist", "-format_whitelist", "-show_entries", "-of"},
		Dir:   t.dir, Isolate: t.w.Isolate,
		Limits: tool.Limits{Timeout: 2 * time.Minute, CPU: 2 * time.Minute, Memory: t.w.Limits.Memory, DirSize: t.disk()},
		OnLine: func(l string) {
			if out.Len() < 1<<20 {
				out.WriteString(l + "\n")
			}
		},
	})
	if err != nil {
		var exit *tool.ExitError
		if errors.As(err, &exit) && exit.Signal == "" {
			return m, fail(FailUnsupported, "This is not a video or audio file that can be converted, or it is damaged.", err)
		}
		return m, err
	}
	var p probeOutput
	if err := json.Unmarshal([]byte(out.String()), &p); err != nil {
		return m, damaged(err)
	}
	m.duration = number(p.Format.Duration)
	for _, s := range p.Streams {
		known := codecs[s.Codec]
		switch {
		case s.Type == "video" && m.video < 0 && s.Disposition.AttachedPic == 0 && s.Width > 0 && s.Height > 0:
			if !known {
				return m, fail(FailUnsupported, "The video uses a format that cannot be converted.", fmt.Errorf("codec %q", s.Codec))
			}
			if int64(s.Width)*int64(s.Height) > int64(t.w.maxPixels()) {
				return m, fail(FailTooLarge, "The video's picture is too large.", fmt.Errorf("%dx%d", s.Width, s.Height))
			}
			m.video, m.width, m.height, m.fps = s.Index, s.Width, s.Height, ratio(s.FrameRate, "/")
			if sar := ratio(s.SampleAspect, ":"); sar > 0.1 && sar < 10 {
				m.width = max(1, int(math.Round(float64(m.width)*sar)))
			}
			for _, d := range s.SideData {
				if q := int(math.Round(d.Rotation/90)) % 4; q == 1 || q == -1 || q == 3 || q == -3 {
					m.width, m.height = m.height, m.width
				}
			}
			m.duration = pick(m.duration, number(s.Duration))
		case s.Type == "audio" && m.audio < 0 && known && s.Channels > 0:
			m.audio, m.channels = s.Index, s.Channels
			m.duration = pick(m.duration, number(s.Duration))
		}
	}
	return m, t.tooLong(m.duration)
}

// tooLong checks a length, with a second's grace. It is asked about the source,
// which may not say how long it is (a browser's own recordings do not) or lie,
// and again about what came out of it.
func (t *task) tooLong(seconds float64) error {
	if limit := t.w.maxDuration(); seconds > limit.Seconds()+1 {
		return fail(FailTooLong, "The recording is longer than the "+limit.String()+" allowed.", nil)
	}
	return nil
}

// overrun is how much past the longest recording ffmpeg goes before it stops:
// enough that the result shows the source was too long, even with a picture
// only every few seconds, so a recording is never cut short in silence.
const overrun = 30

// number parses a duration; anything odd ("N/A", negative, NaN) is 0.
func number(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func ratio(s, sep string) float64 {
	a, b, ok := strings.Cut(s, sep)
	if d := number(b); ok && d > 0 {
		return number(a) / d
	}
	return 0
}

func (t *task) disk() int64 { return t.w.maxSource(t.job.Kind) + t.w.maxOutput() }

// ffmpeg reads the source once and writes every output named in args.
func (t *task) ffmpeg(ctx context.Context, m media, args []string) error {
	in := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-progress", "pipe:1", "-nostats", "-y",
		"-protocol_whitelist", "file", "-format_whitelist", containers,
		"-max_pixels", strconv.Itoa(t.w.maxPixels()), "-t", strconv.Itoa(int(t.w.maxDuration().Seconds()) + overrun)}
	if t.w.Threads > 0 {
		in = append(in, "-threads", strconv.Itoa(t.w.Threads))
	}
	in = append(in, "-i", "file:"+t.in)
	limit := t.w.maxTime(t.job.Kind)
	return tool.Run(ctx, tool.Cmd{
		Path: pick(t.w.Tools.FFmpeg, "ffmpeg"), Args: append(in, args...),
		Flags: []string{"-hide_banner", "-nostdin", "-loglevel", "-progress", "-nostats", "-y", "-protocol_whitelist", "-format_whitelist",
			"-max_pixels", "-t", "-threads", "-i", "-filter_complex", "-map", "-map_metadata", "-map_chapters", "-1", "-sn", "-dn", "-vn", "-an",
			"-c:v", "-c:a", "-preset", "-profile:v", "-level:v", "-crf", "-maxrate", "-bufsize", "-force_key_frames", "-sc_threshold", "-fps_mode",
			"-b:a", "-ac", "-ar", "-f", "-movflags", "-hls_time", "-hls_playlist_type", "-hls_segment_type", "-hls_flags",
			"-hls_fmp4_init_filename", "-hls_segment_filename"},
		Dir: t.dir, Isolate: t.w.Isolate,
		Limits: tool.Limits{Timeout: limit, CPU: 8 * limit, Memory: t.w.Limits.Memory, DirSize: t.disk(), FileSize: t.w.maxOutput()},
		OnLine: func(l string) {
			// Microseconds of the recording done so far (named "ms" by mistake, long ago).
			if v, ok := strings.CutPrefix(l, "out_time_ms="); ok && m.duration > 0 {
				t.p.set(0.9 * number(v) / 1e6 / m.duration)
			}
		},
	})
}

// rung is one step of the ladder: the picture fits in a 16:9 box whose short
// side is height, whichever way up it is.
type rung struct {
	height, maxrate int
}

var ladder = []rung{{144, 160_000}, {240, 300_000}, {360, 600_000}, {720, 1_800_000}}

type size2 struct {
	rung
	name string
	w, h int
}

// steps picks the rungs a picture of w by h fills without being enlarged; one
// smaller than them all keeps its own size.
func steps(w, h int) []size2 {
	short, long := float64(min(w, h)), float64(max(w, h))
	down := func(v int) int { return max(2, v/2*2) } // H.264 has no odd sizes
	// Rounded to the nearest even size, but never past the source's own.
	even := func(v float64, source int) int { return min(max(2, int(math.Round(v/2))*2), down(source)) }
	var out []size2
	for _, r := range ladder {
		f := min(float64(r.height)/short, float64(r.height)*16/9/long)
		if f > 1 {
			continue
		}
		out = append(out, size2{r, strconv.Itoa(r.height) + "p", even(float64(w)*f, w), even(float64(h)*f, h)})
	}
	if len(out) == 0 {
		out = append(out, size2{ladder[0], strconv.Itoa(min(w, h)) + "p", down(w), down(h)})
	}
	return out
}

const (
	segmentSeconds = 6
	audioRate      = "64k"
	// what the encoder settings below produce: H.264 Main, level 3.1; AAC-LC
	videoCodec, audioCodec = "avc1.4d401f", "mp4a.40.2"
)

func hls(name string) []string {
	return []string{"-map_metadata", "-1", "-map_chapters", "-1", "-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments", "-hls_fmp4_init_filename", "init.mp4",
		// Relative to the working folder, so no "%" in a temporary path is taken for a pattern.
		"-hls_segment_filename", "out/" + name + "/seg_%05d.m4s", "out/" + name + "/index.m3u8"}
}

func aac(m media, rate string) []string {
	return []string{"-c:a", "aac", "-b:a", rate, "-ac", strconv.Itoa(min(m.channels, 2)), "-ar", "44100"}
}

// video makes the ladder. Each rendition has its own folder; the sound is one
// rendition shared by all, so switching quality never repeats it, and listening
// alone costs only its bytes.
func (t *task) video(ctx context.Context) (Result, error) {
	m, err := t.probe(ctx)
	if err != nil {
		return Result{}, err
	}
	if m.video < 0 {
		return Result{}, fail(FailUnsupported, "The file has no video in it.", nil)
	}
	sizes := steps(m.width, m.height)

	var graph strings.Builder
	fmt.Fprintf(&graph, "[0:%d]", m.video)
	if m.fps == 0 || m.fps > 31 {
		graph.WriteString("fps=30,")
	}
	fmt.Fprintf(&graph, "split=%d", len(sizes))
	for i := range sizes {
		fmt.Fprintf(&graph, "[s%d]", i)
	}
	for i, s := range sizes {
		fmt.Fprintf(&graph, ";[s%d]scale=%d:%d:flags=bicubic,setsar=1,format=yuv420p[v%d]", i, s.w, s.h, i)
	}
	args := []string{"-filter_complex", graph.String()}
	for i, s := range sizes {
		args = append(args, "-map", fmt.Sprintf("[v%d]", i), "-an", "-sn", "-dn",
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "main", "-level:v", "3.1",
			// Constant quality with a ceiling: slides and talking heads cost far less than the ceiling.
			"-crf", "24", "-maxrate", strconv.Itoa(s.maxrate), "-bufsize", strconv.Itoa(2*s.maxrate),
			// Key frames at the same moments in every rendition, so a player can switch.
			"-force_key_frames", "expr:gte(t,n_forced*2)", "-sc_threshold", "0", "-fps_mode", "vfr")
		if t.w.Threads > 0 {
			args = append(args, "-threads", strconv.Itoa(t.w.Threads))
		}
		args = append(args, hls(s.name)...)
		if err := t.mkdir(s.name); err != nil {
			return Result{}, err
		}
	}
	if m.audio >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d", m.audio), "-vn", "-sn", "-dn")
		args = append(append(args, aac(m, audioRate)...), hls("audio")...)
		if err := t.mkdir("audio"); err != nil {
			return Result{}, err
		}
	}
	if err := t.ffmpeg(ctx, m, args); err != nil {
		return Result{}, err
	}

	r := Result{Width: m.width, Height: m.height, Playlist: t.key("master.m3u8")}
	var tracks []track
	for _, s := range sizes {
		k, err := t.track(s.name)
		if err != nil {
			return Result{}, err
		}
		k.w, k.h = s.w, s.h
		tracks = append(tracks, k)
		r.Duration = max(r.Duration, k.duration)
	}
	var sound *track
	if m.audio >= 0 {
		k, err := t.track("audio")
		if err != nil {
			return Result{}, err
		}
		sound = &k
		r.Duration = max(r.Duration, k.duration)
	}
	if err := t.tooLong(r.Duration); err != nil {
		return Result{}, err
	}
	if err := t.write("master.m3u8", master(tracks, sound, min(m.channels, 2))); err != nil {
		return Result{}, err
	}
	if sound != nil {
		tracks = append(tracks, *sound)
	}
	for _, k := range tracks {
		r.Renditions = append(r.Renditions, Rendition{Name: k.name, Key: t.key(k.name + "/index.m3u8"), MediaType: mediaTypes[".m3u8"],
			Width: k.w, Height: k.h, Bandwidth: k.average, Bytes: k.bytes})
	}
	return r, nil
}

// audio makes one AAC file, which everything plays, and one smaller Opus file.
func (t *task) audio(ctx context.Context) (Result, error) {
	m, err := t.probe(ctx)
	if err != nil {
		return Result{}, err
	}
	if m.audio < 0 {
		return Result{}, fail(FailUnsupported, "The file has no sound in it.", nil)
	}
	src := []string{"-map", fmt.Sprintf("0:%d", m.audio), "-vn", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1"}
	args := slices.Concat(src, aac(m, "96k"), []string{"-movflags", "+faststart", "-f", "mp4", "out/audio.m4a"},
		src, []string{"-c:a", "libopus", "-b:a", "48k", "-ac", strconv.Itoa(min(m.channels, 2)), "-ar", "48000", "-f", "webm", "out/audio.webm"})
	if err := t.ffmpeg(ctx, m, args); err != nil {
		return Result{}, err
	}
	// The source may not say how long it is, or lie; the result does not, and
	// probe refuses it if it is too long.
	t.in = filepath.Join(t.out, "audio.m4a")
	made, err := t.probe(ctx)
	if err != nil {
		return Result{}, err
	}
	if made.duration <= 0 {
		return Result{}, damaged(errors.New("no sound came out"))
	}
	r := Result{Duration: made.duration}
	for _, f := range [][2]string{{"aac", "audio.m4a"}, {"opus", "audio.webm"}} {
		n, err := t.size(f[1])
		if err != nil {
			return Result{}, err
		}
		r.Renditions = append(r.Renditions, Rendition{Name: f[0], Key: t.key(f[1]), MediaType: mediaTypes[filepath.Ext(f[1])],
			Bandwidth: int(float64(n) * 8 / made.duration), Bytes: n})
	}
	return r, nil
}
