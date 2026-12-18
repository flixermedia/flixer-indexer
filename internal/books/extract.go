package books

import (
	"archive/zip"
	"encoding/xml"
	"html"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const maxZipEntryBytes = 16 * 1024 * 1024

// EPUBMetadata holds metadata and optional cover image extracted from an EPUB file.
type EPUBMetadata struct {
	Title       string
	Author      string
	Description string
	ISBN        string
	Cover       []byte
}

var (
	isbnPattern      = regexp.MustCompile(`^(?:97[89])?\d{9}[\dXx]$`)
	brTagPattern     = regexp.MustCompile(`(?i)<br\s*/?>`)
	blockEndPattern  = regexp.MustCompile(`(?i)</(?:p|div|h[1-6]|li|blockquote)>`)
	htmlTagPattern   = regexp.MustCompile(`<[^>]+>`)
	multiBlankLine   = regexp.MustCompile(`\n{3,}`)
)

func cleanDescription(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = brTagPattern.ReplaceAllString(s, "\n")
	s = blockEndPattern.ReplaceAllString(s, "\n\n")
	s = htmlTagPattern.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	s = strings.Join(lines, "\n")
	s = multiBlankLine.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func cleanISBN(raw string) string {
	s := strings.NewReplacer("-", "", " ", "", "isbn:", "", "ISBN:", "").Replace(strings.TrimSpace(raw))
	if isbnPattern.MatchString(s) {
		return strings.ToUpper(s)
	}
	return ""
}

func readZipFile(f *zip.File, limit int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(limit) {
		return nil, io.ErrShortBuffer
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}

// ExtractEPUB reads basic Dublin Core metadata and the cover image from an EPUB archive.
func ExtractEPUB(filePath string) (EPUBMetadata, error) {
	var out EPUBMetadata
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return out, err
	}
	defer zr.Close()

	byName := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		byName[path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))] = f
	}

	containerFile := byName["META-INF/container.xml"]
	if containerFile == nil {
		return out, nil
	}
	containerXML, err := readZipFile(containerFile, 256*1024)
	if err != nil {
		return out, err
	}
	var container struct {
		Rootfiles []struct {
			FullPath string `xml:"full-path,attr"`
		} `xml:"rootfiles>rootfile"`
	}
	if err := xml.Unmarshal(containerXML, &container); err != nil || len(container.Rootfiles) == 0 {
		return out, nil
	}
	opfPath := path.Clean(strings.ReplaceAll(container.Rootfiles[0].FullPath, "\\", "/"))
	opfFile := byName[opfPath]
	if opfFile == nil {
		return out, nil
	}
	opfBytes, err := readZipFile(opfFile, 2*1024*1024)
	if err != nil {
		return out, err
	}

	var pkg struct {
		Metadata struct {
			Titles       []string `xml:"title"`
			Creators     []string `xml:"creator"`
			Descriptions []string `xml:"description"`
			Identifiers  []struct {
				Value  string `xml:",chardata"`
				Scheme string `xml:"scheme,attr"`
			} `xml:"identifier"`
			Meta []struct {
				Name    string `xml:"name,attr"`
				Content string `xml:"content,attr"`
			} `xml:"meta"`
		} `xml:"metadata"`
		Manifest []struct {
			ID         string `xml:"id,attr"`
			Href       string `xml:"href,attr"`
			MediaType  string `xml:"media-type,attr"`
			Properties string `xml:"properties,attr"`
		} `xml:"manifest>item"`
	}
	if err := xml.Unmarshal(opfBytes, &pkg); err != nil {
		return out, nil
	}

	if len(pkg.Metadata.Titles) > 0 {
		out.Title = strings.TrimSpace(pkg.Metadata.Titles[0])
	}
	if len(pkg.Metadata.Creators) > 0 {
		out.Author = strings.TrimSpace(pkg.Metadata.Creators[0])
	}
	if len(pkg.Metadata.Descriptions) > 0 {
		out.Description = cleanDescription(pkg.Metadata.Descriptions[0])
	}
	for _, id := range pkg.Metadata.Identifiers {
		if cleaned := cleanISBN(id.Value); cleaned != "" {
			out.ISBN = cleaned
			break
		}
	}

	var coverID string
	for _, m := range pkg.Metadata.Meta {
		if strings.EqualFold(m.Name, "cover") && strings.TrimSpace(m.Content) != "" {
			coverID = strings.TrimSpace(m.Content)
			break
		}
	}
	var coverHref string
	for _, item := range pkg.Manifest {
		if !strings.HasPrefix(strings.ToLower(item.MediaType), "image/") {
			continue
		}
		if strings.Contains(strings.ToLower(item.Properties), "cover-image") || (coverID != "" && item.ID == coverID) {
			coverHref = item.Href
			break
		}
		if coverHref == "" && strings.Contains(strings.ToLower(item.ID), "cover") {
			coverHref = item.Href
		}
	}
	if coverHref != "" {
		resolved := path.Clean(path.Join(path.Dir(opfPath), strings.ReplaceAll(coverHref, "\\", "/")))
		if cf := byName[resolved]; cf != nil {
			if data, err := readZipFile(cf, maxZipEntryBytes); err == nil {
				out.Cover = data
			}
		}
	}
	return out, nil
}

// ExtractCBZCover returns the first image entry from a CBZ archive.
func ExtractCBZCover(filePath string) ([]byte, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	var candidates []*zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasPrefix(path.Base(f.Name), ".") {
			continue
		}
		switch strings.ToLower(filepath.Ext(f.Name)) {
		case ".jpg", ".jpeg", ".png", ".webp":
			candidates = append(candidates, f)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		return strings.ToLower(candidates[i].Name) < strings.ToLower(candidates[j].Name)
	})
	return readZipFile(candidates[0], maxZipEntryBytes)
}
