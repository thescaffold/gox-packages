package transcode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// LibreOffice is stood in for by a script that checks how it was called: the
// conversion itself is not tested here.
func fakeOffice(t *testing.T) (path, log string) {
	log = filepath.Join(t.TempDir(), "calls")
	return program(t, `
for a in "$@"; do last=$a; case "$a" in -env:UserInstallation=file://*) user=${a#-env:UserInstallation=file://};; esac; done
echo "$*" >> `+log+`
env | cut -d= -f1 | sort | tr '\n' ' ' >> `+log+`
grep -q DisableMacrosExecution "$user/user/registrymodifications.xcu" || exit 9
test -f "$last" || exit 8
printf '%%PDF-1.7 stand-in' > out/in.pdf
`), log
}

func ole(streams ...string) []byte {
	b := []byte("\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1" + strings.Repeat("\x00", 504))
	for _, s := range streams {
		for _, c := range utf16.Encode([]rune(s)) {
			b = append(b, byte(c), byte(c>>8))
		}
		b = append(b, 0, 0)
	}
	return b
}

func TestDocument_IsRecognisedByItsContentsAndConverted(t *testing.T) {
	t.Setenv("DB_PASS", "hunter2")
	b := newBench(t)
	var log string
	b.Tools.Soffice, log = fakeOffice(t)
	for name, c := range map[string]struct {
		data []byte
		args string
	}{
		"docx": {zipOf(t, map[string]string{"[Content_Types].xml": "<x/>", "word/document.xml": "<x/>"}), "pdf:writer_pdf_Export --outdir"},
		"xlsx": {zipOf(t, map[string]string{"xl/workbook.xml": "<x/>"}), "pdf:calc_pdf_Export"},
		"pptx": {zipOf(t, map[string]string{"ppt/presentation.xml": "<x/>"}), "pdf:impress_pdf_Export"},
		"odt":  {zipOf(t, map[string]string{"mimetype": "application/vnd.oasis.opendocument.text"}), "pdf:writer_pdf_Export"},
		"doc":  {ole("Root Entry", "WordDocument"), "pdf:writer_pdf_Export"},
		"xls":  {ole("Workbook"), "pdf:calc_pdf_Export"},
		"ppt":  {ole("PowerPoint Document"), "pdf:impress_pdf_Export"},
		"rtf":  {[]byte(`{\rtf1 hello}`), "pdf:writer_pdf_Export"},
	} {
		t.Run(name, func(t *testing.T) {
			b.t = t
			_ = os.Remove(log)
			j := b.run(b.submit(KindDocument, c.data))
			r, err := j.Results()
			if err != nil {
				t.Fatalf("%+v", j)
			}
			if r.PDF != j.Root()+"/1/document.pdf" || !strings.HasPrefix(string(b.get(r.PDF)), "%PDF-") {
				t.Fatalf("%+v", r)
			}
			calls, _ := os.ReadFile(log)
			if !strings.Contains(string(calls), c.args) || !strings.Contains(string(calls), "/in."+name) || strings.Contains(string(calls), "DB_PASS") {
				t.Fatalf("called with %s", calls)
			}
		})
	}
}

func TestDocument_Refused(t *testing.T) {
	b := newBench(t)
	marker := filepath.Join(t.TempDir(), "ran")
	b.Tools.Soffice = program(t, "touch "+marker)
	for name, c := range map[string]struct {
		data []byte
		code string
	}{
		"password":   {ole("EncryptedPackage", "WordDocument"), FailProtected},
		"web page":   {[]byte("<html><img src='http://127.0.0.1/x'></html>"), FailUnsupported},
		"pdf":        {[]byte("%PDF-1.7"), FailUnsupported},
		"plain zip":  {zipOf(t, map[string]string{"a.txt": "x"}), FailUnsupported},
		"broken zip": {[]byte("PK\x03\x04 and then nothing"), FailDamaged},
		"other OLE":  {ole("MSI table"), FailUnsupported},
		"zip bomb":   {zipOf(t, map[string]string{"word/document.xml": strings.Repeat("\x00", maxUnpacked+1)}), FailTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			b.t = t
			b.wantFailed(b.run(b.submit(KindDocument, c.data)), c.code)
		})
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the converter was shown a file it should not have been")
	}
	// LibreOffice exits with 0 when it gives up; no PDF is what gives it away.
	b.t = t
	b.wantFailed(b.run(b.submit(KindDocument, []byte(`{\rtf1 x}`))), FailDamaged)
}
