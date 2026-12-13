package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"mime"
	"slices"
	"strings"
)

var resourceTypes = map[string]string{
	"jpg": "image/jpeg", "jpeg": "image/jpeg", "png": "image/png", "gif": "image/gif",
	"webp": "image/webp", "avif": "image/avif", "svg": "image/svg+xml", "ico": "image/vnd.microsoft.icon",
	"pdf":  "application/pdf",
	"doc":  "application/msword",
	"xls":  "application/vnd.ms-excel",
	"ppt":  "application/vnd.ms-powerpoint",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"wav":  "audio/wav",
	"mp3":  "audio/mpeg",
	"ogg":  "audio/ogg",
	"zip":  "application/zip",
	"rar":  "application/vnd.rar",
	"7z":   "application/x-7z-compressed",
	"mp4":  "video/mp4",
	"mov":  "video/quicktime",
	"webm": "video/webm",
}

var resourceTypeAliases = map[string][]string{
	"ico": {"image/x-icon"},
	"wav": {"audio/wave", "audio/x-wav", "audio/vnd.wave"},
	"ogg": {"application/ogg"},
	"zip": {"application/x-zip-compressed"},
	"rar": {"application/x-rar-compressed"},
}

func supportedExtensions() string {
	return strings.Join(slices.Sorted(maps.Keys(resourceTypes)), ", ")
}

func matchesType(ext, header string) bool {
	typ, _, err := mime.ParseMediaType(header)
	return err == nil && (typ == resourceTypes[ext] || typ == "application/octet-stream" || slices.Contains(resourceTypeAliases[ext], typ))
}

func matchesResource(ctx context.Context, ext string, r *io.SectionReader) bool {
	input := downloadReaderAt{ctx, r}
	switch ext {
	case "pdf":
		return matchesPDF(input, r.Size())
	case "doc", "xls", "ppt":
		return matchesBinaryOffice(ext, input, r.Size())
	case "docx", "xlsx", "pptx":
		return matchesOpenXML(ext, input, r.Size())
	case "mp3":
		return matchesMP3(input, r.Size())
	case "ogg":
		return matchesOgg(input, r.Size())
	case "wav":
		return matchesWAV(input, r.Size())
	case "zip":
		return matchesZIP(input, r.Size())
	case "rar":
		return matchesRAR(input, r.Size())
	case "7z":
		return matches7z(input, r.Size())
	case "mp4", "mov":
		return matchesMovie(ext, input, r.Size())
	case "webm":
		return matchesWebM(input, r.Size())
	default:
		return matchesImage(ext, downloadReader{ctx, r}, r.Size())
	}
}

func matchesPDF(r io.ReaderAt, size int64) bool {
	var header [9]byte
	if _, err := r.ReadAt(header[:], 0); err != nil || string(header[:5]) != "%PDF-" {
		return false
	}
	version := header[5:8]
	if !(version[0] == '1' && version[1] == '.' && version[2] >= '0' && version[2] <= '7' || string(version) == "2.0") ||
		header[8] != '\r' && header[8] != '\n' {
		return false
	}
	var tail [1024]byte
	end := tail[:min(size, int64(len(tail)))]
	_, err := r.ReadAt(end, size-int64(len(end)))
	return err == nil && bytes.HasSuffix(bytes.TrimRight(end, "\x00\t\n\f\r "), []byte("%%EOF"))
}

func matchesImage(ext string, r io.Reader, size int64) bool {
	switch ext {
	case "jpg", "jpeg":
		_, err := jpeg.DecodeConfig(r)
		return err == nil
	case "png":
		_, err := png.DecodeConfig(r)
		return err == nil
	case "gif":
		_, err := gif.DecodeConfig(r)
		return err == nil
	case "svg":
		input := bufio.NewReader(r)
		if prefix, _ := input.Peek(3); string(prefix) == "\xef\xbb\xbf" {
			input.Discard(3)
		}
		return validSVG(input)
	case "webp":
		var data [26]byte
		if _, err := io.ReadFull(r, data[:min(size, int64(len(data)))]); err != nil ||
			size < 20 || string(data[:4]) != "RIFF" || int64(binary.LittleEndian.Uint32(data[4:]))+8 != size || string(data[8:12]) != "WEBP" {
			return false
		}
		chunkSize := int64(binary.LittleEndian.Uint32(data[16:]))
		if chunkSize < 5 || chunkSize > size-20 {
			return false
		}
		switch string(data[12:16]) {
		case "VP8 ":
			return chunkSize >= 10 && string(data[23:26]) == "\x9d\x01\x2a"
		case "VP8L":
			return data[20] == 0x2f
		case "VP8X":
			return chunkSize == 10 && size > 30
		}
	case "ico":
		var data [22]byte
		if _, err := io.ReadFull(r, data[:]); err != nil || string(data[:4]) != "\x00\x00\x01\x00" {
			return false
		}
		count := int64(binary.LittleEndian.Uint16(data[4:]))
		imageSize := int64(binary.LittleEndian.Uint32(data[14:]))
		offset := int64(binary.LittleEndian.Uint32(data[18:]))
		return count > 0 && offset >= 6+16*count && imageSize > 0 && offset < size && offset <= size-imageSize
	case "avif":
		input := bufio.NewReader(r)
		var data [16]byte
		if _, err := io.ReadFull(input, data[:]); err != nil || string(data[4:8]) != "ftyp" {
			return false
		}
		end := int64(binary.BigEndian.Uint32(data[:]))
		if end < 16 || end%4 != 0 || end > size-8 {
			return false
		}
		if string(data[8:12]) == "avif" || string(data[8:12]) == "avis" {
			return true
		}
		var brand [4]byte
		for i := int64(16); i < end; i += 4 {
			if _, err := io.ReadFull(input, brand[:]); err != nil {
				return false
			}
			if string(brand[:]) == "avif" || string(brand[:]) == "avis" {
				return true
			}
		}
	}
	return false
}

func validSVG(r io.Reader) bool {
	dec := xml.NewDecoder(r)
	depth := 0
	seen := false
	for {
		token, err := dec.Token()
		if err != nil {
			return err == io.EOF && seen && depth == 0
		}
		switch v := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				if seen || v.Name.Local != "svg" || (v.Name.Space != "" && v.Name.Space != "http://www.w3.org/2000/svg") {
					return false
				}
				seen = true
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(v)) != 0 {
				return false
			}
		}
	}
}
