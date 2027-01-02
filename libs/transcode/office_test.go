//go:build unix

package transcode

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// These tests run the real LibreOffice on documents that try to do more than be
// printed.

const odtMime = "application/vnd.oasis.opendocument.text"

// odt is a text document with the given scripts and body, and extra files.
func odt(t *testing.T, scripts, body string, extra map[string]string) []byte {
	manifest := `<?xml version="1.0" encoding="UTF-8"?><manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0" manifest:version="1.2">` +
		`<manifest:file-entry manifest:full-path="/" manifest:version="1.2" manifest:media-type="` + odtMime + `"/><manifest:file-entry manifest:full-path="content.xml" manifest:media-type="text/xml"/>`
	files := map[string]string{"mimetype": odtMime,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?><office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"` +
			` xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:svg="urn:oasis:names:tc:opendocument:xmlns:svg-compatible:1.0" xmlns:xlink="http://www.w3.org/1999/xlink"` +
			` xmlns:script="urn:oasis:names:tc:opendocument:xmlns:script:1.0" xmlns:ooo="http://openoffice.org/2004/office" xmlns:dom="http://www.w3.org/2001/xml-events" office:version="1.2">` + scripts + `<office:body><office:text><text:p>Hello</text:p>` + body + `</office:text></office:body></office:document-content>`}
	for n, b := range extra {
		files[n] = b
		kind := "text/xml"
		if strings.HasSuffix(n, ".png") {
			kind = "image/png"
		}
		manifest += `<manifest:file-entry manifest:full-path="` + n + `" manifest:media-type="` + kind + `"/>`
	}
	files["META-INF/manifest.xml"] = manifest + `</manifest:manifest>`
	return zipOf(t, files)
}

// docx is a Word document with the given body; r2 is a picture at address.
func docx(t *testing.T, body, address string) []byte {
	const (
		head = `<?xml version="1.0" encoding="UTF-8"?>`
		rels = head + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
		kind = `http://schemas.openxmlformats.org/officeDocument/2006/relationships`
	)
	files := map[string]string{
		"[Content_Types].xml": head + `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
			`<Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"_rels/.rels": rels + `<Relationship Id="r1" Type="` + kind + `/officeDocument" Target="word/document.xml"/></Relationships>`,
		"word/document.xml": head + `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="` + kind + `" xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing"` +
			` xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:pic="http://schemas.openxmlformats.org/drawingml/2006/picture"><w:body>` + body + `</w:body></w:document>`,
	}
	if address != "" {
		files["word/_rels/document.xml.rels"] = rels + `<Relationship Id="r2" Type="` + kind + `/image" Target="` + address + `" TargetMode="External"/></Relationships>`
	}
	return zipOf(t, files)
}

const docxPicture = `<w:p><w:r><w:drawing><wp:inline distT="0" distB="0" distL="0" distR="0"><wp:extent cx="1800000" cy="1800000"/><wp:docPr id="1" name="p"/><a:graphic>` +
	`<a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/picture"><pic:pic><pic:nvPicPr><pic:cNvPr id="1" name="p"/><pic:cNvPicPr/></pic:nvPicPr>` +
	`<pic:blipFill><a:blip r:link="r2"/><a:stretch><a:fillRect/></a:stretch></pic:blipFill><pic:spPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="1800000" cy="1800000"/></a:xfrm>` +
	`<a:prstGeom prst="rect"><a:avLst/></a:prstGeom></pic:spPr></pic:pic></a:graphicData></a:graphic></wp:inline></w:drawing></w:r></w:p>`

func docxField(instruction string) string {
	return `<w:p><w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText xml:space="preserve"> ` + instruction + ` </w:instrText></w:r><w:r><w:fldChar w:fldCharType="separate"/></w:r>` +
		`<w:r><w:t>old</w:t></w:r><w:r><w:fldChar w:fldCharType="end"/></w:r></w:p>`
}

func rtfField(instruction string) []byte {
	return []byte(`{\rtf1\ansi Hello {\field{\*\fldinst ` + instruction + `}{\fldrslt old}}\par}`)
}

func picture(href string) string {
	return `<text:p><draw:frame text:anchor-type="as-char" svg:width="5cm" svg:height="5cm"><draw:image xlink:href="` + href + `" xlink:type="simple" xlink:show="embed" xlink:actuate="onLoad"/></draw:frame></text:p>`
}

func section(href string) string {
	return `<text:section text:name="s"><text:section-source xlink:href="` + href + `" xlink:type="simple"/><text:p>old</text:p></text:section>`
}

// permissive writes data beside a LibreOffice profile that trusts it, and
// returns the command that opens it.
func permissive(t *testing.T, data []byte) *exec.Cmd {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // it is trusted by its real path
	if err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "profile", "user")
	if err := os.MkdirAll(user, 0o700); err != nil {
		t.Fatal(err)
	}
	const scripting = `<item oor:path="/org.openoffice.Office.Common/Security/Scripting">`
	open := `<?xml version="1.0" encoding="UTF-8"?><oor:items xmlns:oor="http://openoffice.org/2001/registry" xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
` + scripting + `<prop oor:name="MacroSecurityLevel" oor:op="fuse"><value>0</value></prop></item>
` + scripting + `<prop oor:name="SecureURL" oor:op="fuse"><value><it>file://` + dir + `</it></value></prop></item>
<item oor:path="/org.openoffice.Office.Writer/Content/Update"><prop oor:name="Link" oor:op="fuse"><value>0</value></prop></item></oor:items>`
	in := filepath.Join(dir, "in.odt")
	for n, b := range map[string][]byte{filepath.Join(user, "registrymodifications.xcu"): []byte(open), in: data} {
		if err := os.WriteFile(n, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "soffice", "-env:UserInstallation=file://"+filepath.Join(dir, "profile"), "--headless", "--norestore", "--nologo", "--nofirststartwizard", in)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "SAL_USE_VCLPLUGIN=svp")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// wouldWork opens data as a person who trusts it would, until done says that
// what the document tries has happened.
func wouldWork(t *testing.T, data []byte, done func() bool) {
	t.Helper()
	cmd := permissive(t, data)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Cancel()
		_ = cmd.Wait()
	}()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("the attempt does not work even when it is allowed, so this test shows nothing: %s", out.String())
}

func (b *bench) pdf(data []byte) []byte {
	b.t.Helper()
	j := b.run(b.submit(KindDocument, data))
	r, err := j.Results()
	if err != nil {
		b.t.Fatalf("%+v", j)
	}
	return b.get(r.PDF)
}

var pageObject = regexp.MustCompile(`/Type\s*/Page[^s]`)

func pages(pdf []byte) int     { return len(pageObject.FindAll(pdf, -1)) }
func pictures(pdf []byte) bool { return bytes.Contains(pdf, []byte("/Subtype/Image")) }

func TestLibreOffice_Prints(t *testing.T) {
	needTools(t, "soffice")
	b := newBench(t)
	for name, c := range map[string]struct {
		data  []byte
		pages int
	}{
		"docx": {docx(t, `<w:p><w:r><w:t>One</w:t></w:r></w:p><w:p><w:r><w:br w:type="page"/><w:t>Two</w:t></w:r></w:p>`, ""), 2}, "odt": {odt(t, "", "", nil), 1}, "rtf": {[]byte(`{\rtf1\ansi One\page Two\page Three}`), 3},
	} {
		t.Run(name, func(t *testing.T) {
			b.t = t
			if n := pages(b.pdf(c.data)); n != c.pages {
				t.Fatalf("%d pages, want %d", n, c.pages)
			}
		})
	}
	b.t = t
	b.wantFailed(b.run(b.submit(KindDocument, []byte("PK\x03\x04 cut short"))), FailDamaged)
}

// The document is first opened by a LibreOffice that trusts it, to show that its
// macro works: without that, "nothing happened" would prove nothing.
func TestLibreOffice_RunsNoMacros(t *testing.T) {
	needTools(t, "soffice")
	marker := filepath.Join(t.TempDir(), "ran")
	const lib = `<?xml version="1.0" encoding="UTF-8"?>`
	doc := odt(t, `<office:scripts><office:event-listeners><script:event-listener script:language="ooo:script" script:event-name="dom:load" xlink:type="simple"`+
		` xlink:href="vnd.sun.star.script:Standard.Module1.Main?language=Basic&amp;location=document"/></office:event-listeners></office:scripts>`, "", map[string]string{
		"Basic/script-lc.xml":          lib + `<!DOCTYPE library:libraries PUBLIC "-//OpenOffice.org//DTD OfficeDocument 1.0//EN" "libraries.dtd"><library:libraries xmlns:library="http://openoffice.org/2000/library" xmlns:xlink="http://www.w3.org/1999/xlink"><library:library library:name="Standard" library:link="false"/></library:libraries>`,
		"Basic/Standard/script-lb.xml": lib + `<!DOCTYPE library:library PUBLIC "-//OpenOffice.org//DTD OfficeDocument 1.0//EN" "library.dtd"><library:library xmlns:library="http://openoffice.org/2000/library" library:name="Standard" library:readonly="false" library:passwordprotected="false"><library:element library:name="Module1"/></library:library>`,
		"Basic/Standard/Module1.xml":   lib + `<!DOCTYPE script:module PUBLIC "-//OpenOffice.org//DTD OfficeDocument 1.0//EN" "module.dtd"><script:module xmlns:script="http://openoffice.org/2000/script" script:name="Module1" script:language="StarBasic" script:moduleType="normal">Sub Main` + "\nn = FreeFile\nOpen &quot;" + marker + "&quot; For Output As #n\nPrint #n, 1\nClose #n\nEnd Sub</script:module>",
	})
	wouldWork(t, doc, func() bool { _, err := os.Stat(marker); return err == nil })
	_ = os.Remove(marker)
	newBench(t).pdf(doc)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the document's macro ran")
	}
}

func testPicture(t *testing.T) []byte {
	m := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for i := range 64 * 64 {
		m.Set(i%64, i/64, color.RGBA{uint8(i), uint8(i / 16), 90, 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// What a document names elsewhere stays out of the PDF: a web address is not
// asked, and another job's file is not read. A picture inside the document does
// come out, so its absence means something.
func TestLibreOffice_FollowsNoLinks(t *testing.T) {
	needTools(t, "soffice")
	var asked atomic.Int32
	img := testPicture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	}))
	defer srv.Close()
	other := t.TempDir()
	for n, b := range map[string][]byte{"p.png": img, "t.txt": []byte(strings.Repeat("private\n", 400))} {
		if err := os.WriteFile(filepath.Join(other, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := newBench(t)
	if pdf := b.pdf(odt(t, "", picture("Pictures/p.png"), map[string]string{"Pictures/p.png": string(img)})); !pictures(pdf) {
		t.Fatal("the document's own picture is missing")
	}
	web, file, text := srv.URL+"/p.png", "file://"+other+"/p.png", "file://"+other+"/t.txt"
	for name, data := range map[string][]byte{
		"odt picture, web":          odt(t, "", picture(web), nil),
		"odt picture, file":         odt(t, "", picture(file), nil),
		"odt section, file":         odt(t, "", section(text), nil),
		"docx picture, web":         docx(t, docxPicture, web),
		"docx picture, file":        docx(t, docxPicture, file),
		"docx INCLUDEPICTURE, web":  docx(t, docxField(`INCLUDEPICTURE &quot;`+web+`&quot; \d`), ""),
		"docx INCLUDEPICTURE, file": docx(t, docxField(`INCLUDEPICTURE &quot;`+file+`&quot; \d`), ""),
		"docx INCLUDETEXT, file":    docx(t, docxField(`INCLUDETEXT &quot;`+text+`&quot;`), ""),
		"rtf INCLUDEPICTURE, web":   rtfField(`INCLUDEPICTURE "` + web + `" \\d`),
		"rtf INCLUDEPICTURE, file":  rtfField(`INCLUDEPICTURE "` + file + `" \\d`),
	} {
		t.Run(name, func(t *testing.T) {
			b.t = t
			asked.Store(0)
			if pdf := b.pdf(data); asked.Load() != 0 || pictures(pdf) || pages(pdf) != 1 {
				t.Fatalf("%d web requests, picture %v, %d pages", asked.Load(), pictures(pdf), pages(pdf))
			}
		})
	}
}
