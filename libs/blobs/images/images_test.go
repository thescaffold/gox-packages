package images

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/image/webp"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/fs"
	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

// quarters is red, green / blue, white, clockwise from the top left: any turn or
// mirror of it is a different picture.
func quarters(w, h int) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.NRGBA{R: 230, A: 255}
			switch {
			case x >= w/2 && y < h/2:
				c = color.NRGBA{G: 230, A: 255}
			case x < w/2 && y >= h/2:
				c = color.NRGBA{B: 230, A: 255}
			case x >= w/2:
				c = color.NRGBA{R: 230, G: 230, B: 230, A: 255}
			}
			m.SetNRGBA(x, y, c)
		}
	}
	return m
}

func name(c color.Color) string {
	r, g, b, _ := c.RGBA()
	hi := func(v uint32) bool { return v > 0x7000 }
	switch {
	case hi(r) && hi(g) && hi(b):
		return "w"
	case hi(r):
		return "r"
	case hi(g):
		return "g"
	case hi(b):
		return "b"
	}
	return "?"
}

// corners reads the colours top left, top right, bottom left, bottom right.
func corners(m image.Image) string {
	b := m.Bounds()
	x0, x1 := b.Min.X+b.Dx()/4, b.Min.X+b.Dx()*3/4
	y0, y1 := b.Min.Y+b.Dy()/4, b.Min.Y+b.Dy()*3/4
	return name(m.At(x0, y0)) + name(m.At(x1, y0)) + name(m.At(x0, y1)) + name(m.At(x1, y1))
}

const secretPlace = "GPS-6.5244N-3.3792E"

// exif is a directory with an orientation, and a note standing for a location.
func exif(o int) []byte {
	var b bytes.Buffer
	b.WriteString("MM\x00*\x00\x00\x00\x08")
	be := func(v any) { _ = binary.Write(&b, binary.BigEndian, v) }
	be(uint16(2))
	be([]uint16{0x010E, 2})
	be([]uint32{uint32(len(secretPlace)), 38})
	be([]uint16{0x0112, 3})
	be(uint32(1))
	be([]uint16{uint16(o), 0})
	be(uint32(0))
	b.WriteString(secretPlace)
	return b.Bytes()
}

func jpegWith(t *testing.T, m image.Image, o int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
	seg := append([]byte("Exif\x00\x00"), exif(o)...)
	out := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, byte((len(seg) + 2) >> 8), byte(len(seg) + 2)}, seg...)
	return append(out, b.Bytes()[2:]...)
}

func pngChunk(kind string, data []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	out = append(append(out, kind...), data...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[4:]))
}

func pngBytes(t *testing.T, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var jpegOnly = Options{Formats: []Format{JPEG}}

func TestGenerate_TurnsEveryOrientationTheRightWayUp(t *testing.T) {
	// What each orientation makes of a stored "rgbw".
	want := map[int]string{0: "rgbw", 1: "rgbw", 2: "grwb", 3: "wbgr", 4: "bwrg", 5: "rbgw", 6: "brwg", 7: "wgbr", 8: "gwrb", 9: "rgbw"}
	for o, corner := range want {
		set, err := Generate(t.Context(), bytes.NewReader(jpegWith(t, quarters(800, 400), o)), jpegOnly)
		if err != nil {
			t.Fatal(err)
		}
		w, h := 800, 400
		if o >= 5 && o <= 8 {
			w, h = 400, 800
		}
		if set.Width != w || set.Height != h {
			t.Errorf("orientation %d: %dx%d, want %dx%d", o, set.Width, set.Height, w, h)
		}
		for _, v := range set.Variants {
			m, err := jpeg.Decode(bytes.NewReader(v.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if got := corners(m); got != corner {
				t.Errorf("orientation %d %s: %s, want %s", o, v.Name, got, corner)
			}
			if m.Bounds().Dx() != v.Width || m.Bounds().Dy() != v.Height || (w > h) != (v.Width > v.Height) {
				t.Errorf("orientation %d %s: %v, says %dx%d", o, v.Name, m.Bounds(), v.Width, v.Height)
			}
			if bytes.Contains(v.Bytes(), []byte(secretPlace)) || bytes.Contains(v.Bytes(), []byte("Exif")) {
				t.Errorf("%s keeps the original's metadata", v.Name)
			}
		}
	}
}

func TestGenerate_OrientationInPNGAndWebP(t *testing.T) {
	raw := pngBytes(t, quarters(400, 200))
	withExif := append(append(append([]byte{}, raw[:33]...), pngChunk("eXIf", exif(6))...), raw[33:]...)
	set, err := Generate(t.Context(), bytes.NewReader(withExif), jpegOnly)
	if err != nil || set.Width != 200 || set.Height != 400 {
		t.Fatalf("png: %dx%d %v", set.Width, set.Height, err)
	}
	chunk := append(binary.LittleEndian.AppendUint32([]byte("EXIF"), uint32(len(exif(8)))), exif(8)...)
	if got := orientation("webp", append([]byte("RIFF\x00\x00\x00\x00WEBPJUNK\x01\x00\x00\x00x\x00"), chunk...)); got != 8 {
		t.Fatalf("webp: %d", got)
	}
}

func widthsOf(s Set) (out []int) {
	for _, v := range s.Variants {
		if !v.Thumbnail {
			out = append(out, v.Width)
		}
	}
	return out
}

func TestGenerate_NeverEnlarges(t *testing.T) {
	for _, c := range []struct {
		w, h int
		want string
	}{{2000, 10, "[320 640 960 1600]"}, {1600, 10, "[320 640 960 1600]"}, {1200, 10, "[320 640 960 1200]"}, {1000, 10, "[320 640 960]"}, {200, 100, "[200]"}, {1, 1, "[1]"}} {
		set, err := Generate(t.Context(), bytes.NewReader(pngBytes(t, image.NewGray(image.Rect(0, 0, c.w, c.h)))), jpegOnly)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(widthsOf(set)); got != c.want {
			t.Errorf("%dx%d: %s, want %s", c.w, c.h, got, c.want)
		}
		for _, v := range set.Variants {
			if v.Width > c.w || v.Height > c.h || v.Width < 1 || v.Height < 1 {
				t.Errorf("%dx%d: %s is %dx%d", c.w, c.h, v.Name, v.Width, v.Height)
			}
		}
	}
}

func TestGenerate_RefusesBombsBeforeDecoding(t *testing.T) {
	// A PNG whose header claims 60000 by 60000 pixels, with next to nothing behind it.
	hdr := func(w, h uint32, depth byte) []byte {
		ihdr := binary.BigEndian.AppendUint32(nil, w)
		ihdr = binary.BigEndian.AppendUint32(ihdr, h)
		ihdr = append(ihdr, depth, 6, 0, 0, 0)
		return append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", ihdr)...)
	}
	for n, raw := range map[string][]byte{"wide and tall": hdr(60000, 60000, 8), "one very long side": hdr(20000, 1, 8), "16 bits a channel": hdr(6000, 6000, 16)} {
		if _, err := Generate(t.Context(), bytes.NewReader(raw), jpegOnly); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: %v", n, err)
		}
	}
	if _, err := Generate(t.Context(), bytes.NewReader(make([]byte, 101)), Options{MaxBytes: 100, Formats: []Format{JPEG}}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("bytes: %v", err)
	}
	for n, raw := range map[string]string{"text": "hello", "svg": "<svg xmlns='http://www.w3.org/2000/svg'/>", "empty": ""} {
		if _, err := Generate(t.Context(), strings.NewReader(raw), jpegOnly); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", n, err)
		}
	}
	whole := pngBytes(t, quarters(300, 300))
	if _, err := Generate(t.Context(), bytes.NewReader(whole[:len(whole)/2]), jpegOnly); !errors.Is(err, ErrCorrupt) {
		t.Errorf("half a file: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Generate(ctx, bytes.NewReader(whole), jpegOnly); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestGenerate_AnimationGivesItsFirstFrame(t *testing.T) {
	pal := color.Palette{color.Black, color.RGBA{R: 230, A: 255}, color.RGBA{B: 230, A: 255}}
	g := gif.GIF{}
	for i := range 2 {
		m := image.NewPaletted(image.Rect(0, 0, 400, 400), pal)
		for j := range m.Pix {
			m.Pix[j] = uint8(i + 1)
		}
		g.Image, g.Delay = append(g.Image, m), append(g.Delay, 10)
	}
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, &g); err != nil {
		t.Fatal(err)
	}
	set, err := Generate(t.Context(), &b, jpegOnly)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := jpeg.Decode(bytes.NewReader(set.Variants[0].Bytes()))
	if corners(m) != "rrrr" {
		t.Fatalf("%s", corners(m))
	}
}

func TestShrink_AveragesWithoutDrift(t *testing.T) {
	src := image.NewNRGBA(image.Rect(5, 7, 5+97, 7+61)) // odd sizes, and an origin that is not 0,0
	for i := range src.Pix {
		src.Pix[i] = 200
		if i%4 == 3 {
			src.Pix[i] = 128
		}
	}
	out := shrink(src, 13, 7)
	for i, v := range out.Pix {
		want := 200
		if i%4 == 3 {
			want = 128
		}
		if d := int(v) - want; d < -1 || d > 1 {
			t.Fatalf("byte %d is %d, want %d", i, v, want)
		}
	}
	// A transparent pixel's colour must not bleed into its neighbours.
	src = image.NewNRGBA(image.Rect(0, 0, 2, 1))
	src.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	src.SetNRGBA(1, 0, color.NRGBA{G: 255, A: 0})
	if c := shrink(src, 1, 1).NRGBAAt(0, 0); c.R != 255 || c.G != 0 || c.A != 128 {
		t.Fatalf("%v", c)
	}
}

func needTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s is not installed", n)
		}
	}
}

func TestStore_WebPAndAVIF(t *testing.T) {
	needTools(t, "cwebp", "avifenc", "avifdec")
	base, err := fs.New(t.TempDir(), fs.Config{})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := objectstore.ForWorkspace(base, "a")
	ctx := t.Context()
	if _, err := st.Put(ctx, "ws/a/up/photo", bytes.NewReader(jpegWith(t, quarters(1000, 500), 6)), objectstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	set, err := Store(ctx, st, "ws/a/up/photo", "ws/a/out/photo", Options{Widths: []int{100, 400}})
	if err != nil {
		t.Fatal(err)
	}
	if set.Width != 500 || set.Height != 1000 || len(set.Variants) != 6 {
		t.Fatalf("%+v", set)
	}
	for _, v := range set.Variants {
		rc, info, err := st.Get(ctx, v.Key, nil)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(rc)
		_ = rc.Close()
		if info.MediaType != "image/"+string(v.Format) || info.Size != v.Size || bytes.Contains(b.Bytes(), []byte(secretPlace)) {
			t.Fatalf("%s: %+v", v.Name, info)
		}
		var m image.Image
		if v.Format == WebP {
			m, err = webp.Decode(&b)
		} else {
			m, err = avifToImage(t, b.Bytes())
		}
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if corners(m) != "brwg" || m.Bounds().Dx() != v.Width || m.Bounds().Dy() != v.Height {
			t.Fatalf("%s: %s %v", v.Name, corners(m), m.Bounds())
		}
	}
	if got, want := set.Srcset(WebP, func(v Variant) string { return "/i/" + v.Name }), "/i/100.webp 100w, /i/400.webp 400w"; got != want {
		t.Fatalf("srcset %q", got)
	}
	// Neither end can leave the workspace.
	if _, err := Store(ctx, st, "ws/b/up/photo", "ws/a/out", Options{}); !errors.Is(err, objectstore.ErrForbidden) {
		t.Fatalf("source elsewhere: %v", err)
	}
	if _, err := Store(ctx, st, "ws/a/up/photo", "ws/b/out", jpegOnly); !errors.Is(err, objectstore.ErrForbidden) {
		t.Fatalf("destination elsewhere: %v", err)
	}
}

func avifToImage(t *testing.T, b []byte) (image.Image, error) {
	t.Helper()
	dir := t.TempDir()
	in, out := filepath.Join(dir, "a.avif"), filepath.Join(dir, "a.png")
	if err := os.WriteFile(in, b, 0o600); err != nil {
		return nil, err
	}
	if o, err := exec.Command("avifdec", in, out).CombinedOutput(); err != nil {
		return nil, errors.New(string(o))
	}
	f, err := os.Open(out)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return png.Decode(f)
}

func TestGenerate_SaysWhenAnEncoderIsMissing(t *testing.T) {
	_, err := Generate(t.Context(), strings.NewReader("x"), Options{Encoders: map[Format]Encoder{WebP: WebPEncoder{Path: "no-such-cwebp"}}})
	if !errors.Is(err, tool.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestGenerate_LargePhotograph(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	start := time.Now()
	set, err := Generate(t.Context(), bytes.NewReader(jpegWith(t, quarters(6000, 4000), 1)), jpegOnly)
	if err != nil || len(set.Variants) != 5 {
		t.Fatalf("%v", err)
	}
	t.Logf("24 megapixels in %s", time.Since(start))
}
