// Package images makes the versions of a picture a web page asks for: several
// widths and a thumbnail, in WebP and AVIF, never larger than the original.
//
// The picture is untrusted. It is decoded by Go's own decoders (JPEG, PNG, GIF,
// WebP), after its header has been checked against a pixel limit, and the
// programs that write WebP and AVIF are given pixels this package produced,
// never the file itself. Because every version is made from pixels, nothing
// else in the file survives: no camera, no location, no comments. The one tag
// that matters, orientation, is applied first.
//
// Colour profiles go too: a wide-gamut photograph is read as sRGB.
package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // decoders image.Decode may use
	_ "image/jpeg"
	_ "image/png"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
)

var (
	// ErrUnsupported: not a picture this package reads.
	ErrUnsupported = errors.New("images: not a JPEG, PNG, GIF or WebP picture")
	// ErrTooLarge: more bytes or more pixels than Options allow.
	ErrTooLarge = errors.New("images: the picture is too large")
	// ErrCorrupt: the header is a picture's, the rest cannot be read.
	ErrCorrupt = errors.New("images: the picture is damaged")
)

// Format is what a version is encoded as.
type Format string

const (
	WebP Format = "webp"
	AVIF Format = "avif"
	JPEG Format = "jpeg"
)

// MediaType is the format's Content-Type.
func (f Format) MediaType() string { return "image/" + string(f) }

const (
	// maxEdge is WebP's limit on either side of a picture.
	maxEdge = 16383

	defaultMaxBytes  = 25 << 20
	defaultMaxPixels = 40_000_000
	defaultTimeout   = 5 * time.Minute
)

// Options say which versions to make. The zero value makes WebP and AVIF at
// 320, 640, 960 and 1600 pixels wide and a 256 pixel thumbnail.
type Options struct {
	// Widths of the versions. A width beyond the original's is left out; when
	// the original is narrower than the widest, a version at its own width is made.
	Widths []int
	// Thumbnail is the thumbnail's longest side. Negative makes none.
	Thumbnail int
	Formats   []Format

	// MaxBytes (25 MiB) and MaxPixels (40 million) bound what is read and
	// decoded. A decoded pixel takes up to 8 bytes; pictures with 16 bits a
	// channel count double.
	MaxBytes  int64
	MaxPixels int
	// Timeout bounds the whole job (5 minutes).
	Timeout time.Duration

	// Encoders replace or add to the built-in ones.
	Encoders map[Format]Encoder
}

func (o Options) withDefaults() (Options, error) {
	if len(o.Widths) == 0 {
		o.Widths = []int{320, 640, 960, 1600}
	}
	if o.Thumbnail == 0 {
		o.Thumbnail = 256
	}
	if len(o.Formats) == 0 {
		o.Formats = []Format{WebP, AVIF}
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = defaultMaxBytes
	}
	if o.MaxPixels <= 0 {
		o.MaxPixels = defaultMaxPixels
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	o.Widths = slices.Clone(o.Widths)
	slices.Sort(o.Widths)
	o.Widths = slices.Compact(o.Widths)
	if o.Widths[0] <= 0 || o.Widths[len(o.Widths)-1] > maxEdge || o.Thumbnail > maxEdge {
		return o, fmt.Errorf("images: widths must be between 1 and %d", maxEdge)
	}
	enc := map[Format]Encoder{WebP: WebPEncoder{}, AVIF: AVIFEncoder{}, JPEG: JPEGEncoder{}}
	for f, e := range o.Encoders {
		enc[f] = e
	}
	o.Encoders = enc
	for _, f := range o.Formats {
		e, ok := enc[f]
		if !ok {
			return o, fmt.Errorf("images: no encoder for %q", f)
		}
		// Say that a program is missing before doing the work, not after.
		if c, ok := e.(interface{ Available() error }); ok {
			if err := c.Available(); err != nil {
				return o, err
			}
		}
	}
	return o, nil
}

// Variant is one version of a picture.
type Variant struct {
	Name      string `json:"name"` // "960.webp", "thumb.avif"
	Key       string `json:"key,omitempty"`
	Format    Format `json:"format"`
	MediaType string `json:"mediaType"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Size      int64  `json:"size"`
	Thumbnail bool   `json:"thumbnail,omitempty"`

	data []byte
}

// Bytes is the encoded version (after Generate).
func (v Variant) Bytes() []byte { return v.data }

// Set is every version of one picture, narrowest first.
type Set struct {
	// Width and Height of the original, the right way up.
	Width    int       `json:"width"`
	Height   int       `json:"height"`
	Variants []Variant `json:"variants"`
}

// Srcset is the value of an <img> or <source> srcset attribute for one format,
// with url giving each version's address. Thumbnails are not part of it.
func (s Set) Srcset(f Format, url func(Variant) string) string {
	var parts []string
	for _, v := range s.Variants {
		if v.Format == f && !v.Thumbnail {
			parts = append(parts, url(v)+" "+strconv.Itoa(v.Width)+"w")
		}
	}
	return strings.Join(parts, ", ")
}

// Generate reads a picture and returns its versions in memory.
func Generate(ctx context.Context, r io.Reader, opts Options) (Set, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return Set{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	raw, err := io.ReadAll(io.LimitReader(r, o.MaxBytes+1))
	if err != nil {
		return Set{}, err
	}
	if int64(len(raw)) > o.MaxBytes {
		return Set{}, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, o.MaxBytes)
	}
	img, orient, err := decode(ctx, raw, o.MaxPixels)
	if err != nil {
		return Set{}, err
	}
	raw = nil

	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if orient >= 5 {
		w, h = h, w
	}
	set := Set{Width: w, Height: h}
	var src image.Image = img
	widths := pickWidths(o.Widths, w)
	scaled := make([]*image.NRGBA, len(widths))
	for i := len(widths) - 1; i >= 0; i-- { // widest first; the rest are made from it
		dw, dh := widths[i], max(1, (h*widths[i]+w/2)/w)
		if i == len(widths)-1 {
			if orient >= 5 {
				scaled[i] = orientate(shrink(src, dh, dw), orient)
			} else {
				scaled[i] = orientate(shrink(src, dw, dh), orient)
			}
			src = scaled[i]
			img = nil // let the full-size pixels go
			continue
		}
		scaled[i] = shrink(src, dw, dh)
	}
	add := func(name string, m *image.NRGBA, thumb bool) error {
		for _, f := range o.Formats {
			var buf bytes.Buffer
			if err := o.Encoders[f].Encode(ctx, m, &buf); err != nil {
				return fmt.Errorf("images: %s: %w", f, err)
			}
			set.Variants = append(set.Variants, Variant{Name: name + "." + string(f), Format: f, MediaType: f.MediaType(),
				Width: m.Rect.Dx(), Height: m.Rect.Dy(), Size: int64(buf.Len()), Thumbnail: thumb, data: buf.Bytes()})
		}
		return nil
	}
	for i, m := range scaled {
		if err := add(strconv.Itoa(widths[i]), m, false); err != nil {
			return Set{}, err
		}
	}
	if o.Thumbnail > 0 {
		tw, th := fit(w, h, o.Thumbnail)
		from := scaled[len(scaled)-1]
		for _, m := range scaled { // the smallest that is large enough
			if m.Rect.Dx() >= tw && m.Rect.Dy() >= th {
				from = m
				break
			}
		}
		tw, th = min(tw, from.Rect.Dx()), min(th, from.Rect.Dy())
		if err := add("thumb", shrink(from, tw, th), true); err != nil {
			return Set{}, err
		}
	}
	return set, nil
}

// Store makes the versions of the picture at srcKey and writes them under
// dstPrefix ("<dstPrefix>/960.webp"). Nothing is written unless every version
// could be made. Pass a store confined with objectstore.ForWorkspace, so that
// neither key can name another workspace's object.
func Store(ctx context.Context, st objectstore.ObjectStore, srcKey, dstPrefix string, opts Options) (Set, error) {
	rc, info, err := st.Get(ctx, srcKey, nil)
	if err != nil {
		return Set{}, err
	}
	defer func() { _ = rc.Close() }()
	limit := opts.MaxBytes
	if limit <= 0 {
		limit = defaultMaxBytes
	}
	if info.Size > limit {
		return Set{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, info.Size, limit)
	}
	set, err := Generate(ctx, rc, opts)
	if err != nil {
		return Set{}, err
	}
	for i := range set.Variants {
		v := &set.Variants[i]
		v.Key = strings.TrimSuffix(dstPrefix, "/") + "/" + v.Name
		if _, err := st.Put(ctx, v.Key, bytes.NewReader(v.data), objectstore.PutOptions{MediaType: v.MediaType}); err != nil {
			return Set{}, err
		}
		v.data = nil
	}
	return set, nil
}

// decode reads the pixels, after checking from the header that there are not
// too many of them, and says how the picture is to be turned.
func decode(ctx context.Context, raw []byte, maxPixels int) (image.Image, int, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if errors.Is(err, image.ErrFormat) {
		return nil, 0, ErrUnsupported
	}
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if !readable(format) { // some other package registered another decoder
		return nil, 0, ErrUnsupported
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, 0, ErrCorrupt
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if cfg.ColorModel == color.RGBA64Model || cfg.ColorModel == color.NRGBA64Model {
		pixels *= 2
	}
	if cfg.Width > maxEdge || cfg.Height > maxEdge || pixels > int64(maxPixels) {
		return nil, 0, fmt.Errorf("%w: %d by %d pixels", ErrTooLarge, cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(&ctxReader{ctx: ctx, b: raw})
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if b := img.Bounds(); b.Empty() || b.Dx() > cfg.Width || b.Dy() > cfg.Height {
		return nil, 0, ErrCorrupt
	}
	return img, orientation(format, raw), nil
}

func readable(format string) bool {
	switch format {
	case "jpeg", "png", "gif", "webp":
		return true
	}
	return false
}

// ctxReader hands the decoder small pieces and stops when ctx ends: a few
// megabytes of JPEG can ask for hours of work in thousands of tiny scans.
type ctxReader struct {
	ctx context.Context
	b   []byte
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), 4096)], r.b)
	r.b = r.b[n:]
	return n, nil
}

// pickWidths keeps the widths below w, and w itself when the list goes on
// beyond it and the last width kept is not nearly the same.
func pickWidths(widths []int, w int) []int {
	var out []int
	for _, x := range widths {
		if x <= w {
			out = append(out, x)
		}
	}
	if widest := widths[len(widths)-1]; w < widest && (len(out) == 0 || w*10 > out[len(out)-1]*11) {
		out = append(out, w)
	}
	return out
}

// fit is the size of a w by h picture whose longest side is at most edge.
func fit(w, h, edge int) (int, int) {
	if w <= edge && h <= edge {
		return w, h
	}
	if w >= h {
		return edge, max(1, (h*edge+w/2)/w)
	}
	return max(1, (w*edge+h/2)/h), edge
}
