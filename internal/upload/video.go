package upload

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// isVideoFile reports whether an .mp4 file has a video track, since the same
// extension is used for songs. A file that cannot be understood is not called a
// video; the server has the final say on it.
func isVideoFile(path string) bool {
	if !strings.EqualFold(filepath.Ext(path), ".mp4") {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return false
	}
	return hasVideoTrack(file, 0, info.Size())
}

// hasVideoTrack looks for a video handler at moov/trak/mdia/hdlr. It reads only
// box headers, so the size of the file does not matter.
func hasVideoTrack(reader io.ReaderAt, start, end int64) bool {
	var header [16]byte
	for start+8 <= end {
		if _, err := reader.ReadAt(header[:8], start); err != nil {
			return false
		}
		size, headerSize := int64(binary.BigEndian.Uint32(header[:4])), int64(8)
		switch size {
		case 0: // The box runs to the end.
			size = end - start
		case 1: // The size did not fit in 32 bits and follows the type.
			if _, err := reader.ReadAt(header[8:], start+8); err != nil {
				return false
			}
			size, headerSize = int64(binary.BigEndian.Uint64(header[8:])), 16
		}
		if size < headerSize || size > end-start {
			return false
		}

		switch string(header[4:8]) {
		case "moov", "trak", "mdia":
			if hasVideoTrack(reader, start+headerSize, start+size) {
				return true
			}
		case "hdlr":
			// The handler type follows the version, flags and a reserved field.
			var handler [4]byte
			if _, err := reader.ReadAt(handler[:], start+headerSize+8); err == nil && string(handler[:]) == "vide" {
				return true
			}
		}
		start += size
	}
	return false
}
