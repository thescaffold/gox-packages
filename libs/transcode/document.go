package transcode

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/thescaffold/gox-packages/libs/blobs/images"
	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

func (t *task) image(ctx context.Context) (Result, error) {
	f, err := os.Open(t.in)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = f.Close() }()
	o := t.w.Images
	o.MaxBytes, o.MaxPixels = t.w.maxSource(KindImage), t.w.maxPixels()
	if o.Encoders == nil {
		o.Encoders = map[images.Format]images.Encoder{
			images.WebP: images.WebPEncoder{Path: t.w.Tools.CWebP, TempDir: t.dir}, images.AVIF: images.AVIFEncoder{Path: t.w.Tools.AVIFEnc, TempDir: t.dir},
		}
	}
	set, err := images.Generate(ctx, f, o)
	var exit *tool.ExitError
	if errors.As(err, &exit) {
		// The encoders are given pixels, not the file: their trouble is not its fault.
		return Result{}, internal(err)
	}
	if err != nil {
		return Result{}, err
	}
	for i := range set.Variants {
		v := &set.Variants[i]
		if err := t.write(v.Name, string(v.Bytes())); err != nil {
			return Result{}, err
		}
		v.Key = t.key(v.Name)
	}
	return Result{Width: set.Width, Height: set.Height, Images: &set}, nil
}

// office is a document format: the extension LibreOffice is shown and the
// filter that prints it.
type office struct{ ext, filter string }

var (
	word  = "writer_pdf_Export"
	sheet = "calc_pdf_Export"
	slide = "impress_pdf_Export"
)

const (
	maxUnpacked = 1 << 30
	maxEntries  = 20_000
)

// recognise says what a document is from its contents. LibreOffice opens far
// more than office documents (web pages, scripts, drawings from the 1990s), and
// decides for itself what a file is, so nothing unrecognised gets near it.
func recognise(path string) (office, error) {
	unsupported := fail(FailUnsupported, "This is not a Word, Excel, PowerPoint, OpenDocument or RTF document.", nil)
	f, err := os.Open(path)
	if err != nil {
		return office{}, err
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 8)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, []byte(`{\rtf`)):
		return office{"rtf", word}, nil
	case bytes.HasPrefix(head, []byte("PK\x03\x04")):
		return recogniseZip(path, unsupported)
	case bytes.HasPrefix(head, []byte("\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1")):
		return recogniseOLE(f, unsupported)
	}
	return office{}, unsupported
}

func recogniseZip(path string, unsupported error) (office, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return office{}, damaged(err)
	}
	defer func() { _ = z.Close() }()
	if len(z.File) > maxEntries {
		return office{}, fail(FailTooLarge, "The document has too many parts.", nil)
	}
	var kind office
	var total int64
	for _, e := range z.File {
		if k, ok := map[string]office{
			"word/document.xml": {"docx", word}, "xl/workbook.xml": {"xlsx", sheet}, "ppt/presentation.xml": {"pptx", slide}, "xl/workbook.bin": {"xlsb", sheet},
		}[e.Name]; ok {
			kind = k
		}
		r, err := e.Open()
		if err != nil {
			return office{}, damaged(err)
		}
		// Unpack it for real: a zip bomb's own sizes cannot be believed.
		if e.Name == "mimetype" {
			b, _ := io.ReadAll(io.LimitReader(r, 100))
			if k, ok := map[string]office{
				"application/vnd.oasis.opendocument.text": {"odt", word}, "application/vnd.oasis.opendocument.spreadsheet": {"ods", sheet},
				"application/vnd.oasis.opendocument.presentation": {"odp", slide},
			}[strings.TrimSpace(string(b))]; ok {
				kind = k
			}
		}
		n, err := io.Copy(io.Discard, io.LimitReader(r, maxUnpacked-total+1))
		_ = r.Close()
		if total += n; total > maxUnpacked {
			return office{}, fail(FailTooLarge, "The document is too large once unpacked.", nil)
		}
		if err != nil {
			return office{}, damaged(err)
		}
	}
	if kind.ext == "" {
		return office{}, unsupported
	}
	return kind, nil
}

// recogniseOLE tells the older formats apart by the stream each keeps its
// document in; a modern document with a password is kept in the same container.
func recogniseOLE(f *os.File, unsupported error) (office, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return office{}, err
	}
	b, err := io.ReadAll(f) // at most the source limit
	if err != nil {
		return office{}, err
	}
	has := func(name string) bool {
		var u []byte
		for _, c := range utf16.Encode([]rune(name)) {
			u = append(u, byte(c), byte(c>>8))
		}
		return bytes.Contains(b, append(u, 0, 0))
	}
	switch {
	case has("EncryptedPackage"):
		return office{}, fail(FailProtected, "The document is protected with a password. Remove the password and upload it again.", nil)
	case has("WordDocument"):
		return office{"doc", word}, nil
	case has("PowerPoint Document"):
		return office{"ppt", slide}, nil
	case has("Workbook"), has("Book"):
		return office{"xls", sheet}, nil
	}
	return office{}, unsupported
}

// profile is the LibreOffice configuration of one conversion: no macros, no
// links followed, and every web request sent to a proxy that is not there.
// Isolate, or the container's own network rules, are what make the last certain.
const profile = `<?xml version="1.0" encoding="UTF-8"?>
<oor:items xmlns:oor="http://openoffice.org/2001/registry" xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
<item oor:path="/org.openoffice.Office.Common/Security/Scripting"><prop oor:name="MacroSecurityLevel" oor:op="fuse"><value>3</value></prop></item>
<item oor:path="/org.openoffice.Office.Common/Security/Scripting"><prop oor:name="DisableMacrosExecution" oor:op="fuse"><value>true</value></prop></item>
<item oor:path="/org.openoffice.Office.Common/Security/Scripting"><prop oor:name="BlockUntrustedRefererLinks" oor:op="fuse"><value>true</value></prop></item>
<item oor:path="/org.openoffice.Office.Writer/Content/Update"><prop oor:name="Link" oor:op="fuse"><value>2</value></prop></item>
<item oor:path="/org.openoffice.Office.Calc/Content/Update"><prop oor:name="Link" oor:op="fuse"><value>2</value></prop></item>
<item oor:path="/org.openoffice.Inet/Settings"><prop oor:name="ooInetProxyType" oor:op="fuse"><value>2</value></prop></item>
<item oor:path="/org.openoffice.Inet/Settings"><prop oor:name="ooInetHTTPProxyName" oor:op="fuse"><value>127.0.0.1</value></prop></item>
<item oor:path="/org.openoffice.Inet/Settings"><prop oor:name="ooInetHTTPProxyPort" oor:op="fuse"><value>9</value></prop></item>
<item oor:path="/org.openoffice.Inet/Settings"><prop oor:name="ooInetHTTPSProxyName" oor:op="fuse"><value>127.0.0.1</value></prop></item>
<item oor:path="/org.openoffice.Inet/Settings"><prop oor:name="ooInetHTTPSProxyPort" oor:op="fuse"><value>9</value></prop></item>
</oor:items>
`

// document prints an office document to PDF.
func (t *task) document(ctx context.Context) (Result, error) {
	kind, err := recognise(t.in)
	if err != nil {
		return Result{}, err
	}
	t.p.set(0.1)
	src := t.in + "." + kind.ext
	if err := os.Rename(t.in, src); err != nil {
		return Result{}, err
	}
	user := filepath.Join(t.dir, "profile", "user")
	if err := os.MkdirAll(user, 0o700); err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(user, "registrymodifications.xcu"), []byte(profile), 0o600); err != nil {
		return Result{}, err
	}
	install := "-env:UserInstallation=file://" + filepath.Join(t.dir, "profile")
	limit := t.w.maxTime(KindDocument)
	err = tool.Run(ctx, tool.Cmd{
		Path: pick(t.w.Tools.Soffice, "soffice"),
		Args: []string{install, "--headless", "--invisible", "--nologo", "--nodefault", "--norestore", "--nolockcheck", "--nofirststartwizard",
			"--convert-to", "pdf:" + kind.filter, "--outdir", t.out, src},
		Flags: []string{install, "--headless", "--invisible", "--nologo", "--nodefault", "--norestore", "--nolockcheck", "--nofirststartwizard",
			"--convert-to", "--outdir"},
		Dir: t.dir, Isolate: t.w.Isolate,
		Env:    []string{"http_proxy=http://127.0.0.1:9", "https_proxy=http://127.0.0.1:9", "SAL_USE_VCLPLUGIN=svp"},
		Limits: tool.Limits{Timeout: min(limit, 5*time.Minute), CPU: 5 * time.Minute, Memory: t.w.Limits.Memory, DirSize: t.disk(), FileSize: t.w.maxOutput()},
	})
	if err != nil {
		return Result{}, err
	}
	// LibreOffice reports success even when it could not open the file: the PDF is the only proof.
	made := filepath.Join(t.out, "in.pdf")
	f, err := os.Open(made)
	if errors.Is(err, os.ErrNotExist) {
		return Result{}, damaged(errors.New("no PDF came out"))
	}
	if err != nil {
		return Result{}, err
	}
	head := make([]byte, 5)
	_, err = io.ReadFull(f, head)
	_ = f.Close()
	if err != nil || string(head) != "%PDF-" {
		return Result{}, damaged(errors.New("what came out is not a PDF"))
	}
	if err := os.Rename(made, filepath.Join(t.out, "document.pdf")); err != nil {
		return Result{}, err
	}
	return Result{PDF: t.key("document.pdf")}, nil
}
