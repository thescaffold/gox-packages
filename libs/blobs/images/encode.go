package images

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

// Encoder writes a picture in one format.
type Encoder interface {
	Encode(ctx context.Context, img *image.NRGBA, w io.Writer) error
}

// WebPEncoder runs cwebp (libwebp).
type WebPEncoder struct {
	Path    string // default "cwebp"
	Quality int    // 1 to 100, default 75
	TempDir string // default the system's own
}

// AVIFEncoder runs avifenc (libavif 1.0 or later).
type AVIFEncoder struct {
	Path    string // default "avifenc"
	Quality int    // 1 to 100, default 55
	TempDir string // default the system's own
}

// JPEGEncoder needs no program. Transparency becomes white.
type JPEGEncoder struct {
	Quality int // 1 to 100, default 80
}

func quality(q, def int) string {
	if q <= 0 || q > 100 {
		q = def
	}
	return strconv.Itoa(q)
}

func program(path, def string) string {
	if path == "" {
		return def
	}
	return path
}

func available(path string) error {
	if _, err := exec.LookPath(path); err != nil {
		return fmt.Errorf("images: %w: %s", tool.ErrNotFound, path)
	}
	return nil
}

// Available reports whether the program is installed.
func (e WebPEncoder) Available() error { return available(program(e.Path, "cwebp")) }

// Available reports whether the program is installed.
func (e AVIFEncoder) Available() error { return available(program(e.Path, "avifenc")) }

func (e WebPEncoder) Encode(ctx context.Context, img *image.NRGBA, w io.Writer) error {
	return viaPNG(ctx, e.TempDir, img, w, func(in, out string) tool.Cmd {
		return tool.Cmd{Path: program(e.Path, "cwebp"), Flags: []string{"-quiet", "-q", "-m", "-metadata", "-o"},
			Args: []string{"-quiet", "-q", quality(e.Quality, 75), "-m", "4", "-metadata", "none", in, "-o", out}}
	})
}

func (e AVIFEncoder) Encode(ctx context.Context, img *image.NRGBA, w io.Writer) error {
	q := quality(e.Quality, 55)
	return viaPNG(ctx, e.TempDir, img, w, func(in, out string) tool.Cmd {
		return tool.Cmd{Path: program(e.Path, "avifenc"), Flags: []string{"-q", "--qalpha", "-s", "-j", "-d", "-y"},
			Args: []string{"-q", q, "--qalpha", q, "-s", "6", "-j", "2", "-d", "8", "-y", "420", in, out}}
	})
}

func (e JPEGEncoder) Encode(_ context.Context, img *image.NRGBA, w io.Writer) error {
	flat := image.NewRGBA(img.Rect)
	draw.Draw(flat, flat.Rect, image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(flat, flat.Rect, img, img.Rect.Min, draw.Over)
	q := e.Quality
	if q <= 0 || q > 100 {
		q = 80
	}
	return jpeg.Encode(w, flat, &jpeg.Options{Quality: q})
}

// viaPNG hands the pixels to a program as a PNG and copies what it made to w.
func viaPNG(ctx context.Context, tmp string, img *image.NRGBA, w io.Writer, cmd func(in, out string) tool.Cmd) error {
	dir, err := os.MkdirTemp(tmp, "images-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	in, out := filepath.Join(dir, "in.png"), filepath.Join(dir, "out")
	f, err := os.OpenFile(in, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(f, img)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	c := cmd(in, out)
	c.Dir = dir
	c.Limits = tool.Limits{Timeout: 3 * time.Minute, CPU: 5 * time.Minute, DirSize: 1 << 30, FileSize: 256 << 20}
	if err := tool.Run(ctx, c); err != nil {
		return err
	}
	r, err := os.Open(out)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	_, err = io.Copy(w, r)
	return err
}
