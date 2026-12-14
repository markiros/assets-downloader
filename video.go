package main

import (
	"encoding/binary"
	"io"
	"math/bits"
)

func matchesMovie(ext string, r io.ReaderAt, size int64) bool {
	var fileType, movie, media bool
	for offset := int64(0); offset < size; {
		kind, data, end, ok := movieAtom(r, offset, size)
		if !ok {
			return false
		}
		switch kind {
		case "ftyp":
			if fileType || movie || media || !matchesMovieBrand(ext, io.NewSectionReader(r, data, end-data)) {
				return false
			}
			fileType = true
		case "moov":
			if movie || !hasMovieTracks(io.NewSectionReader(r, data, end-data)) {
				return false
			}
			movie = true
		case "mdat":
			media = media || data < end
		}
		offset = end
	}
	return (fileType || ext == "mov") && movie && media
}

// movieAtom returns the bounds of an ISO BMFF or QuickTime atom's payload.
func movieAtom(r io.ReaderAt, offset, limit int64) (kind string, data, end int64, ok bool) {
	var header [8]byte
	if limit-offset < 8 {
		return "", 0, 0, false
	}
	if _, err := r.ReadAt(header[:], offset); err != nil {
		return "", 0, 0, false
	}
	kind = string(header[4:])
	size := uint64(binary.BigEndian.Uint32(header[:4]))
	headerSize := int64(8)
	switch size {
	case 0:
		size = uint64(limit - offset)
	case 1:
		headerSize = 16
		if limit-offset < headerSize {
			return "", 0, 0, false
		}
		if _, err := r.ReadAt(header[:], offset+8); err != nil {
			return "", 0, 0, false
		}
		size = binary.BigEndian.Uint64(header[:])
	}
	if size < uint64(headerSize) || size > uint64(limit-offset) {
		return "", 0, 0, false
	}
	return kind, offset + headerSize, offset + int64(size), true
}

func matchesMovieBrand(ext string, r *io.SectionReader) bool {
	if r.Size() < 8 || r.Size()%4 != 0 {
		return false
	}
	var brand [4]byte
	if _, err := r.ReadAt(brand[:], 0); err != nil {
		return false
	}
	if ext == "mov" {
		if string(brand[:]) == "qt  " {
			return true
		}
		for offset := int64(8); offset < r.Size(); offset += 4 {
			if _, err := r.ReadAt(brand[:], offset); err != nil {
				return false
			}
			if string(brand[:]) == "qt  " {
				return true
			}
		}
		return false
	}
	switch string(brand[:]) {
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9", "mp41", "mp42", "avc1", "dash", "M4V ", "MSNV":
		return true
	default:
		return false
	}
}

func hasMovieTracks(r *io.SectionReader) bool {
	var header, track bool
	for offset := int64(0); offset < r.Size(); {
		kind, payload, next, ok := movieAtom(r, offset, r.Size())
		if !ok {
			return false
		}
		switch kind {
		case "mvhd":
			header = next-payload >= 100
		case "trak":
			track = track || next-payload >= 8
		}
		offset = next
	}
	return header && track
}

const (
	ebmlHeader  = 0x1a45dfa3
	ebmlDocType = 0x4282
	ebmlSegment = 0x18538067
	ebmlInfo    = 0x1549a966
	ebmlTracks  = 0x1654ae6b
	ebmlCluster = 0x1f43b675
	ebmlVoid    = 0xec
)

func matchesWebM(r io.ReaderAt, size int64) bool {
	id, data, end, unknown, ok := ebmlElement(r, 0, size)
	if !ok || id != ebmlHeader || unknown || !hasWebMDocType(io.NewSectionReader(r, data, end-data)) {
		return false
	}
	for offset := end; offset < size; {
		id, data, end, unknown, ok := ebmlElement(r, offset, size)
		if !ok {
			return false
		}
		if id == ebmlSegment {
			return end == size && hasWebMMedia(io.NewSectionReader(r, data, end-data))
		}
		if id != ebmlVoid || unknown {
			return false
		}
		offset = end
	}
	return false
}

func hasWebMDocType(r *io.SectionReader) bool {
	var docType bool
	for offset := int64(0); offset < r.Size(); {
		id, payload, next, unknown, ok := ebmlElement(r, offset, r.Size())
		if !ok || unknown {
			return false
		}
		if id == ebmlDocType {
			if docType || next-payload != 4 {
				return false
			}
			var value [4]byte
			if _, err := r.ReadAt(value[:], payload); err != nil || string(value[:]) != "webm" {
				return false
			}
			docType = true
		}
		offset = next
	}
	return docType
}

func hasWebMMedia(r *io.SectionReader) bool {
	var info, tracks, cluster bool
	for offset := int64(0); offset < r.Size(); {
		id, payload, next, unknown, ok := ebmlElement(r, offset, r.Size())
		if !ok || unknown && id != ebmlCluster {
			return false
		}
		switch id {
		case ebmlInfo:
			info = next > payload
		case ebmlTracks:
			tracks = next > payload
		case ebmlCluster:
			cluster = cluster || next > payload
		}
		offset = next
	}
	return info && tracks && cluster
}

// EBML IDs retain the length marker. Element sizes omit it and reserve all ones
// for elements whose size was unknown when the file was written.
func ebmlElement(r io.ReaderAt, offset, limit int64) (id uint32, data, end int64, unknown, ok bool) {
	var header [12]byte
	if limit-offset < 2 {
		return 0, 0, 0, false, false
	}
	buf := header[:min(int64(len(header)), limit-offset)]
	if _, err := r.ReadAt(buf, offset); err != nil {
		return 0, 0, 0, false, false
	}
	idLen := bits.LeadingZeros8(buf[0]) + 1
	if idLen > 4 || idLen >= len(buf) {
		return 0, 0, 0, false, false
	}
	for _, b := range buf[:idLen] {
		id = id<<8 | uint32(b)
	}
	sizeLen := bits.LeadingZeros8(buf[idLen]) + 1
	if sizeLen > 8 || idLen+sizeLen > len(buf) {
		return 0, 0, 0, false, false
	}
	size := uint64(buf[idLen] & (0xff >> sizeLen))
	for _, b := range buf[idLen+1 : idLen+sizeLen] {
		size = size<<8 | uint64(b)
	}
	data = offset + int64(idLen+sizeLen)
	if size == 1<<(7*sizeLen)-1 {
		return id, data, limit, true, true
	}
	if size > uint64(limit-data) {
		return 0, 0, 0, false, false
	}
	return id, data, data + int64(size), false, true
}
