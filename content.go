package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
)

var imageTypes = map[string]string{
	"jpg": "image/jpeg", "jpeg": "image/jpeg", "png": "image/png", "gif": "image/gif",
	"webp": "image/webp", "avif": "image/avif", "svg": "image/svg+xml", "ico": "image/vnd.microsoft.icon",
}

func matchesType(ext, header string) bool {
	typ, _, err := mime.ParseMediaType(header)
	return err == nil && (typ == imageTypes[ext] || ext == "ico" && typ == "image/x-icon")
}

func matchesImage(ext string, data []byte) bool {
	r := bytes.NewReader(data)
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
		return validSVG(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	case "webp":
		if len(data) < 20 || string(data[:4]) != "RIFF" || int(binary.LittleEndian.Uint32(data[4:]))+8 != len(data) || string(data[8:12]) != "WEBP" {
			return false
		}
		size := int(binary.LittleEndian.Uint32(data[16:]))
		if size < 5 || size > len(data)-20 {
			return false
		}
		switch string(data[12:16]) {
		case "VP8 ":
			return size >= 10 && string(data[23:26]) == "\x9d\x01\x2a"
		case "VP8L":
			return data[20] == 0x2f
		case "VP8X":
			return size == 10 && len(data) > 30
		}
	case "ico":
		if len(data) < 22 || string(data[:4]) != "\x00\x00\x01\x00" {
			return false
		}
		count := int(binary.LittleEndian.Uint16(data[4:]))
		size := int(binary.LittleEndian.Uint32(data[14:]))
		offset := int(binary.LittleEndian.Uint32(data[18:]))
		return count > 0 && offset >= 6+16*count && size > 0 && offset < len(data) && offset <= len(data)-size
	case "avif":
		if len(data) < 16 || string(data[4:8]) != "ftyp" {
			return false
		}
		end := int(binary.BigEndian.Uint32(data))
		if end < 16 || end%4 != 0 || end > len(data)-8 {
			return false
		}
		for i := 8; i < end; i += 4 {
			if i == 12 {
				continue
			} // Minor version, not a brand.
			switch string(data[i : i+4]) {
			case "avif", "avis":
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
