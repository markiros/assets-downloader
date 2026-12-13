package main

import (
	"encoding/binary"
	"io"
)

func matchesWAV(r io.ReaderAt, size int64) bool {
	var header [12]byte
	if _, err := r.ReadAt(header[:], 0); err != nil || string(header[8:]) != "WAVE" {
		return false
	}
	var order binary.ByteOrder
	switch string(header[:4]) {
	case "RIFF":
		order = binary.LittleEndian
	case "RIFX":
		order = binary.BigEndian
	default:
		return false
	}
	if int64(order.Uint32(header[4:]))+8 != size {
		return false
	}

	var chunk [8]byte
	var format [16]byte
	hasFormat := false
	for offset := int64(len(header)); offset <= size-int64(len(chunk)); {
		if _, err := r.ReadAt(chunk[:], offset); err != nil {
			return false
		}
		offset += int64(len(chunk))
		length := int64(order.Uint32(chunk[4:]))
		paddedLength := length + length%2
		if paddedLength > size-offset {
			return false
		}
		switch string(chunk[:4]) {
		case "fmt ":
			if length < int64(len(format)) {
				return false
			}
			if _, err := r.ReadAt(format[:], offset); err != nil || order.Uint16(format[2:]) == 0 ||
				order.Uint32(format[4:]) == 0 || order.Uint16(format[12:]) == 0 {
				return false
			}
			hasFormat = true
		case "data":
			return hasFormat
		}
		offset += paddedLength
	}
	return false
}

func matchesMP3(r io.ReaderAt, size int64) bool {
	var header [10]byte
	if _, err := r.ReadAt(header[:4], 0); err != nil {
		return false
	}
	var offset int64
	if string(header[:3]) == "ID3" {
		if _, err := r.ReadAt(header[4:], 4); err != nil || header[3] < 2 || header[3] > 4 {
			return false
		}
		// ID3v2 stores its size in four seven-bit bytes.
		for _, b := range header[6:] {
			if b&0x80 != 0 {
				return false
			}
			offset = offset<<7 | int64(b)
		}
		offset += int64(len(header))
		if header[3] == 4 && header[5]&0x10 != 0 {
			offset += int64(len(header))
		}
		if _, err := r.ReadAt(header[:4], offset); err != nil {
			return false
		}
	}

	version := header[1] >> 3 & 3
	layer := header[1] >> 1 & 3
	bitrateIndex := header[2] >> 4
	rateIndex := header[2] >> 2 & 3
	if header[0] != 0xff || header[1]&0xe0 != 0xe0 || version == 1 || layer != 1 ||
		bitrateIndex == 0 || bitrateIndex == 15 || rateIndex == 3 || header[3]&3 == 2 {
		return false
	}
	rate := [...]int64{44100, 48000, 32000}[rateIndex]
	v1Bitrates := [...]int64{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	v2Bitrates := [...]int64{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
	frameSize := 144000 * v1Bitrates[bitrateIndex] / rate
	if version != 3 {
		rate /= 2
		if version == 0 {
			rate /= 2
		}
		frameSize = 72000 * v2Bitrates[bitrateIndex] / rate
	}
	frameSize += int64(header[2] >> 1 & 1)
	return frameSize <= size-offset
}

func matchesOgg(r io.ReaderAt, size int64) bool {
	var header [27]byte
	if _, err := r.ReadAt(header[:], 0); err != nil || string(header[:4]) != "OggS" ||
		header[4] != 0 || header[5]&^byte(4) != 2 || binary.LittleEndian.Uint32(header[18:]) != 0 || header[26] == 0 {
		return false
	}
	var segments [255]byte
	table := segments[:header[26]]
	if _, err := r.ReadAt(table, int64(len(header))); err != nil {
		return false
	}
	var payloadSize int64
	for _, length := range table {
		payloadSize += int64(length)
	}
	return payloadSize > 0 && payloadSize <= size-int64(len(header)+len(table))
}
