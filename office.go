package main

import (
	"archive/zip"
	"bufio"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"strings"

	"github.com/richardlehane/mscfb"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

func matchesBinaryOffice(ext string, r io.ReaderAt, size int64) bool {
	// Bound the counts used by the compound file reader before it allocates
	// space for the directory and sector tables.
	var header [76]byte
	if _, err := r.ReadAt(header[:], 0); err != nil || string(header[:8]) != "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1" {
		return false
	}
	version := binary.LittleEndian.Uint16(header[26:])
	shift := binary.LittleEndian.Uint16(header[30:])
	if !(version == 3 && shift == 9 || version == 4 && shift == 12) {
		return false
	}
	sectors := (size >> shift) - 1
	directoryStart := int64(binary.LittleEndian.Uint32(header[48:]))
	if directoryStart >= sectors {
		return false
	}
	for _, offset := range []int{40, 44, 64, 72} {
		if int64(binary.LittleEndian.Uint32(header[offset:])) > sectors {
			return false
		}
	}
	doc, err := mscfb.New(r)
	if err != nil {
		return false
	}
	switch ext {
	case "doc":
		return officeStreamHasPrefix(doc, "WordDocument", "\xec\xa5")
	case "xls":
		return officeStreamHasPrefix(doc, "Workbook", "\x09\x08") ||
			officeStreamHasPrefix(doc, "Book", "\x09\x08")
	case "ppt":
		return officeStreamHasPrefix(doc, "Current User", "\x00\x00\xf6\x0f") &&
			officeStreamHasPrefix(doc, "PowerPoint Document", "")
	}
	return false
}

func officeStreamHasPrefix(doc *mscfb.Reader, name, prefix string) bool {
	for _, entry := range doc.File {
		if len(entry.Path) == 0 && !entry.FileInfo().IsDir() && entry.Size > 0 && strings.EqualFold(entry.Name, name) {
			data := make([]byte, max(1, len(prefix)))
			_, err := io.ReadFull(entry, data)
			return err == nil && strings.HasPrefix(string(data), prefix)
		}
	}
	return false
}

const (
	openXMLNamespace = "http://schemas.openxmlformats.org/"
	strictNamespace  = "http://purl.oclc.org/ooxml/"
)

var openXMLMainParts = map[string]struct {
	contentType, root, namespace string
}{
	"docx": {"wordprocessingml.document", "document", "wordprocessingml"},
	"xlsx": {"spreadsheetml.sheet", "workbook", "spreadsheetml"},
	"pptx": {"presentationml.presentation", "presentation", "presentationml"},
}

func matchesOpenXML(ext string, r io.ReaderAt, size int64) bool {
	var magic [4]byte
	if _, err := r.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "PK\x03\x04" {
		return false
	}
	pkg, err := zip.NewReader(r, size)
	if err != nil {
		return false
	}
	parts := make(map[string]*zip.File)
	for _, part := range pkg.File {
		name, err := url.PathUnescape(part.Name)
		if err != nil {
			return false
		}
		name = foldOfficePartName(name)
		if parts[name] != nil {
			return false
		}
		parts[name] = part
	}

	mainPart := officeMainPart(parts["_rels/.rels"])
	if mainPart == "" || parts[mainPart] == nil {
		return false
	}

	want := openXMLMainParts[ext]
	if officePartContentType(parts["[content_types].xml"], mainPart) != "application/vnd.openxmlformats-officedocument."+want.contentType+".main+xml" {
		return false
	}
	return matchesOfficePartRoot(parts[mainPart], want.root, want.namespace)
}

func matchesOfficePartRoot(part *zip.File, name, namespace string) bool {
	input, err := part.Open()
	if err != nil {
		return false
	}
	defer input.Close()
	dec := officeXMLDecoder(io.LimitReader(input, 1<<20))
	for {
		token, err := dec.Token()
		if err != nil {
			return false
		}
		if root, ok := token.(xml.StartElement); ok {
			return root.Name.Local == name &&
				(root.Name.Space == openXMLNamespace+namespace+"/2006/main" ||
					root.Name.Space == strictNamespace+namespace+"/main")
		}
	}
}

func officeMainPart(part *zip.File) string {
	var rels struct {
		XMLName xml.Name `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationships"`
		Entries []struct {
			Type       string `xml:"Type,attr"`
			Target     string `xml:"Target,attr"`
			TargetMode string `xml:"TargetMode,attr"`
		} `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationship"`
	}
	if !decodeOfficeMetadata(part, &rels) {
		return ""
	}
	var mainPart string
	for _, rel := range rels.Entries {
		if rel.Type != openXMLNamespace+"officeDocument/2006/relationships/officeDocument" &&
			rel.Type != strictNamespace+"officeDocument/relationships/officeDocument" {
			continue
		}
		target, err := url.Parse(rel.Target)
		if mainPart != "" || rel.TargetMode != "" && rel.TargetMode != "Internal" ||
			err != nil || target.Scheme != "" || target.Host != "" || target.Fragment != "" ||
			target.RawQuery != "" || target.ForceQuery {
			return ""
		}
		mainPart = foldOfficePartName(path.Clean(strings.TrimPrefix(target.Path, "/")))
		if mainPart == "." || !fs.ValidPath(mainPart) || strings.Contains(mainPart, "\\") {
			return ""
		}
	}
	return mainPart
}

func officePartContentType(part *zip.File, mainPart string) string {
	var types struct {
		XMLName  xml.Name `xml:"http://schemas.openxmlformats.org/package/2006/content-types Types"`
		Defaults []struct {
			Extension   string `xml:"Extension,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"http://schemas.openxmlformats.org/package/2006/content-types Default"`
		Overrides []struct {
			PartName    string `xml:"PartName,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"http://schemas.openxmlformats.org/package/2006/content-types Override"`
	}
	if !decodeOfficeMetadata(part, &types) {
		return ""
	}
	var mainType string
	var overridden bool
	for _, override := range types.Overrides {
		name, err := url.PathUnescape(override.PartName)
		if err == nil && foldOfficePartName(name) == "/"+mainPart {
			if overridden {
				return ""
			}
			mainType = override.ContentType
			overridden = true
		}
	}
	if overridden {
		return mainType
	}
	extension := strings.TrimPrefix(path.Ext(mainPart), ".")
	for _, fallback := range types.Defaults {
		if strings.EqualFold(fallback.Extension, extension) {
			return fallback.ContentType
		}
	}
	return ""
}

func decodeOfficeMetadata(part *zip.File, output any) bool {
	const maxMetadata = 4 << 20
	if part == nil || part.UncompressedSize64 > maxMetadata {
		return false
	}
	input, err := part.Open()
	if err != nil {
		return false
	}
	defer input.Close()
	bounded := &io.LimitedReader{R: input, N: maxMetadata + 1}
	dec := officeXMLDecoder(bounded)
	if err := dec.Decode(output); err != nil {
		return false
	}
	for {
		token, err := dec.Token()
		if err != nil {
			return err == io.EOF && bounded.N > 0
		}
		switch token := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(token)) != "" {
				return false
			}
		case xml.Comment, xml.ProcInst:
		default:
			return false
		}
	}
}

// OPC compares part names case-insensitively for ASCII letters only.
func foldOfficePartName(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, name)
}

func officeXMLDecoder(input io.Reader) *xml.Decoder {
	buffer := bufio.NewReader(input)
	bom, _ := buffer.Peek(2)
	var order unicode.Endianness
	var label string
	switch string(bom) {
	case "\xff\xfe":
		order, label = unicode.LittleEndian, "utf-16le"
	case "\xfe\xff":
		order, label = unicode.BigEndian, "utf-16be"
	default:
		return xml.NewDecoder(buffer)
	}

	decoded := transform.NewReader(buffer, unicode.UTF16(order, unicode.ExpectBOM).NewDecoder())
	dec := xml.NewDecoder(decoded)
	dec.CharsetReader = func(charset string, r io.Reader) (io.Reader, error) {
		if strings.EqualFold(charset, "utf-16") || strings.EqualFold(charset, label) {
			return r, nil
		}
		return nil, fmt.Errorf("XML encoding %q conflicts with the UTF-16 byte order mark", charset)
	}
	return dec
}
