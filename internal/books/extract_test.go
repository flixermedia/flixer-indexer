package books

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractEPUBAndCBZ(t *testing.T) {
	dir := t.TempDir()
	epubPath := filepath.Join(dir, "sample.epub")
	f, err := os.Create(epubPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	add := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	add("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add("OEBPS/content.opf", `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Test Book</dc:title><dc:creator>Ada Lovelace</dc:creator><dc:description>Summary</dc:description><dc:identifier>978-0-14-044913-6</dc:identifier><meta name="cover" content="cover-img"/></metadata><manifest><item id="cover-img" href="images/cover.jpg" media-type="image/jpeg"/></manifest></package>`)
	add("OEBPS/images/cover.jpg", "fake-jpeg-bytes")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	meta, err := ExtractEPUB(epubPath)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "Test Book" || meta.Author != "Ada Lovelace" || meta.ISBN != "9780140449136" || string(meta.Cover) != "fake-jpeg-bytes" {
		t.Fatalf("unexpected epub metadata: %+v", meta)
	}

	cbzPath := filepath.Join(dir, "issue.cbz")
	cf, err := os.Create(cbzPath)
	if err != nil {
		t.Fatal(err)
	}
	czw := zip.NewWriter(cf)
	w2, _ := czw.Create("002.jpg")
	_, _ = w2.Write([]byte("second"))
	w1, _ := czw.Create("001.jpg")
	_, _ = w1.Write([]byte("first"))
	_ = czw.Close()
	_ = cf.Close()

	cover, err := ExtractCBZCover(cbzPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(cover) != "first" {
		t.Fatalf("expected first page cover, got %q", string(cover))
	}
}
