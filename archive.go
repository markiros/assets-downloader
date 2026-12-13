package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
)

func matchesZIP(r io.ReaderAt, size int64) bool {
	const (
		endSignature = "PK\x05\x06"
		endSize      = 22
		localHeader  = "PK\x03\x04"
	)
	var header [4]byte
	if size < endSize {
		return false
	}
	if _, err := r.ReadAt(header[:], 0); err != nil {
		return false
	}
	start := string(header[:])
	if start != localHeader && start != endSignature && start != "PK\x06\x06" {
		return false
	}

	// The ZIP comment is limited to 65535 bytes after the end record.
	tail := make([]byte, min(size, endSize+65535))
	tailStart := size - int64(len(tail))
	if _, err := r.ReadAt(tail, tailStart); err != nil {
		return false
	}
	for i := bytes.LastIndex(tail[:len(tail)-endSize+4], []byte(endSignature)); i >= 0; i = bytes.LastIndex(tail[:i], []byte(endSignature)) {
		end := tail[i:]
		if int(binary.LittleEndian.Uint16(end[20:])) != len(end)-endSize {
			continue
		}
		dir, ok := readZIPDirectory(r, end, tailStart+int64(i))
		if !ok {
			continue
		}
		if dir.entries == 0 && dir.offset == 0 && dir.length == 0 && start != localHeader {
			return true
		}
		if start != localHeader || dir.entries == 0 || dir.offset < 30 || dir.length/46 < dir.entries {
			continue
		}
		if _, err := r.ReadAt(header[:], int64(dir.offset)); err == nil && string(header[:]) == "PK\x01\x02" {
			return true
		}
	}
	return false
}

type zipDirectory struct {
	entries uint64
	length  uint64
	offset  uint64
}

func readZIPDirectory(r io.ReaderAt, end []byte, endOffset int64) (zipDirectory, bool) {
	le := binary.LittleEndian
	dir := zipDirectory{uint64(le.Uint16(end[10:])), uint64(le.Uint32(end[12:])), uint64(le.Uint32(end[16:]))}
	if dir.entries == 0xffff || dir.length == 0xffffffff || dir.offset == 0xffffffff || le.Uint32(end[4:]) == 0xffffffff {
		if zip64, recordOffset, ok := readZIP64Directory(r, endOffset); ok {
			return zip64, zip64.offset <= recordOffset && zip64.length <= recordOffset-zip64.offset
		}
	}
	return dir, le.Uint32(end[4:]) == 0 && uint64(le.Uint16(end[8:])) == dir.entries &&
		dir.offset <= uint64(endOffset) && dir.length <= uint64(endOffset)-dir.offset
}

func readZIP64Directory(r io.ReaderAt, endOffset int64) (zipDirectory, uint64, bool) {
	le := binary.LittleEndian
	var locator [20]byte
	var record [56]byte
	locatorOffset := endOffset - int64(len(locator))
	if locatorOffset < int64(len(record)) {
		return zipDirectory{}, 0, false
	}
	if _, err := r.ReadAt(locator[:], locatorOffset); err != nil || string(locator[:4]) != "PK\x06\x07" ||
		le.Uint32(locator[4:]) != 0 || le.Uint32(locator[16:]) != 1 {
		return zipDirectory{}, 0, false
	}
	offset := le.Uint64(locator[8:])
	if offset > uint64(locatorOffset-int64(len(record))) {
		return zipDirectory{}, 0, false
	}
	if _, err := r.ReadAt(record[:], int64(offset)); err != nil || string(record[:4]) != "PK\x06\x06" ||
		le.Uint64(record[4:]) != uint64(locatorOffset)-offset-12 || le.Uint64(record[16:]) != 0 ||
		le.Uint64(record[24:]) != le.Uint64(record[32:]) {
		return zipDirectory{}, 0, false
	}
	return zipDirectory{le.Uint64(record[32:]), le.Uint64(record[40:]), le.Uint64(record[48:])}, offset, true
}

func matchesRAR(r io.ReaderAt, size int64) bool {
	var signature [8]byte
	if _, err := r.ReadAt(signature[:], 0); err != nil {
		return false
	}
	if string(signature[:7]) == "Rar!\x1a\x07\x00" {
		const start = 7
		var header [7]byte
		if _, err := r.ReadAt(header[:], start); err != nil || header[2] != 0x73 {
			return false
		}
		length := int64(binary.LittleEndian.Uint16(header[5:]))
		if length < 13 || length > size-start {
			return false
		}
		crc, ok := archiveCRC(r, start+2, length-2)
		return ok && uint16(crc) == binary.LittleEndian.Uint16(header[:])
	}
	if string(signature[:]) != "Rar!\x1a\x07\x01\x00" {
		return false
	}

	const start = 12 // 8-byte signature followed by the header CRC.
	var checksum [4]byte
	if _, err := r.ReadAt(checksum[:], 8); err != nil {
		return false
	}
	// RAR 5 uses at most three bytes for the header size.
	var prefix [3 + binary.MaxVarintLen64]byte
	fields := prefix[:min(int64(len(prefix)), size-start)]
	if _, err := r.ReadAt(fields, start); err != nil {
		return false
	}
	length, lengthBytes := binary.Uvarint(fields)
	if lengthBytes <= 0 || lengthBytes > 3 || length > uint64(size-start-int64(lengthBytes)) {
		return false
	}
	kind, kindBytes := binary.Uvarint(fields[lengthBytes:])
	if kindBytes <= 0 || (kind != 1 && kind != 4) || length < uint64(kindBytes+2) {
		return false
	}
	crc, ok := archiveCRC(r, start, int64(lengthBytes)+int64(length))
	return ok && crc == binary.LittleEndian.Uint32(checksum[:])
}

func matches7z(r io.ReaderAt, size int64) bool {
	var header [32]byte
	const start = int64(len(header))
	le := binary.LittleEndian
	if _, err := r.ReadAt(header[:], 0); err != nil || string(header[:6]) != "7z\xbc\xaf\x27\x1c" ||
		header[6] != 0 || crc32.ChecksumIEEE(header[12:]) != le.Uint32(header[8:]) {
		return false
	}
	offset, length := le.Uint64(header[12:]), le.Uint64(header[20:])
	if offset > uint64(size-start) || length > uint64(size-start)-offset {
		return false
	}
	if length == 0 {
		return offset == 0 && size == start && le.Uint32(header[28:]) == 0
	}
	next := start + int64(offset)
	var kind [1]byte
	if _, err := r.ReadAt(kind[:], next); err != nil || kind[0] != 1 && kind[0] != 0x17 {
		return false
	}
	crc, ok := archiveCRC(r, next, int64(length))
	return ok && crc == le.Uint32(header[28:])
}

func archiveCRC(r io.ReaderAt, offset, length int64) (uint32, bool) {
	checksum := crc32.NewIEEE()
	n, err := io.Copy(checksum, io.NewSectionReader(r, offset, length))
	return checksum.Sum32(), err == nil && n == length
}
