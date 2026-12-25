package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/awesome-goose/goose/modules/sql"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/backend"
	"github.com/thescaffold/gox-packages/libs/transcode"
)

type config struct {
	dsn     string
	blobs   backend.Config
	isolate string // auto, on, off
	worker  transcode.Worker
}

func fromEnv(get func(string) string) (config, error) {
	var c config
	def := func(key, d string) string {
		if v := strings.TrimSpace(get(key)); v != "" {
			return v
		}
		return d
	}
	var errs []error
	number := func(key string, d int64) int64 {
		v := def(key, "")
		if v == "" {
			return d
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive whole number", key))
			return d
		}
		return n
	}

	if c.dsn = get("DATABASE_URL"); c.dsn == "" {
		if def("DB_NAME", "") == "" {
			errs = append(errs, errors.New("set DATABASE_URL, or DB_NAME with DB_HOST, DB_PORT, DB_USER and DB_PASS"))
		}
		c.dsn = sql.PostgresDSN(&sql.Config{Host: def("DB_HOST", "127.0.0.1"), Port: int(number("DB_PORT", 5432)), User: def("DB_USER", ""),
			Pass: get("DB_PASS"), Name: def("DB_NAME", ""), SSLMode: def("DB_SSLMODE", "prefer"), TimeZone: "UTC"})
	}

	var err error
	if c.blobs, err = backend.FromEnv(get); err != nil {
		errs = append(errs, err)
	}
	if len(c.blobs.PresignSecret) == 0 { // a worker signs no links
		c.blobs.PresignSecret = make([]byte, 32)
		_, _ = rand.Read(c.blobs.PresignSecret)
	}

	w := &c.worker
	known := map[string]transcode.Kind{}
	for _, k := range transcode.Kinds() {
		known[string(k)] = k
	}
	for _, s := range strings.Split(def("TRANSCODE_KINDS", "video,audio,image,document"), ",") {
		k, ok := known[strings.TrimSpace(s)]
		if !ok {
			errs = append(errs, fmt.Errorf("TRANSCODE_KINDS: unknown kind %q", s))
			continue
		}
		w.Kinds = append(w.Kinds, k)
	}
	w.Concurrency = int(number("TRANSCODE_CONCURRENCY", 1))
	w.Threads = int(number("TRANSCODE_THREADS", 0))
	w.TempDir = get("TRANSCODE_TMP")
	w.Limits.Output = number("TRANSCODE_MAX_OUTPUT_BYTES", 0)
	w.Limits.Pixels = int(number("TRANSCODE_MAX_PIXELS", 0))
	w.Limits.Memory = number("TRANSCODE_MAX_MEMORY_BYTES", 0)
	w.Limits.Duration = time.Duration(number("TRANSCODE_MAX_MINUTES", 0)) * time.Minute
	w.Limits.Source = map[transcode.Kind]int64{}
	for _, k := range transcode.Kinds() {
		w.Limits.Source[k] = number("TRANSCODE_MAX_"+strings.ToUpper(string(k))+"_BYTES", 0)
	}
	w.Tools = transcode.Tools{FFmpeg: def("TRANSCODE_FFMPEG", "ffmpeg"), FFprobe: def("TRANSCODE_FFPROBE", "ffprobe"),
		Soffice: def("TRANSCODE_SOFFICE", "soffice"), CWebP: def("TRANSCODE_CWEBP", "cwebp"), AVIFEnc: def("TRANSCODE_AVIFENC", "avifenc")}
	switch c.isolate = strings.ToLower(def("TRANSCODE_ISOLATE", "auto")); c.isolate {
	case "auto", "on", "off":
	default:
		errs = append(errs, errors.New("TRANSCODE_ISOLATE must be auto, on or off"))
	}
	return c, errors.Join(errs...)
}
