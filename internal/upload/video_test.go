package upload

import (
	"encoding/binary"
	"slices"
	"testing"
)

func mp4Box(kind string, contents ...string) string {
	body := ""
	for _, content := range contents {
		body += content
	}
	return string(binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))) + kind + body
}

func mp4Track(handler string) string {
	return mp4Box("trak", mp4Box("tkhd", "header"), mp4Box("mdia", mp4Box("hdlr", "\x00\x00\x00\x00\x00\x00\x00\x00", handler)))
}

func TestScanFolderSkipsVideosButKeepsAudioInMP4(t *testing.T) {
	fileType := mp4Box("ftyp", "isom")
	// A media box with a 64-bit size, as large recordings have, placed before the track list.
	largeMedia := "\x00\x00\x00\x01mdat" + string(binary.BigEndian.AppendUint64(nil, 20)) + "data"
	video := fileType + largeMedia + mp4Box("moov", mp4Track("soun"), mp4Track("vide"))

	root := t.TempDir()
	writeSyncFile(t, root, "film.MP4", video)
	writeSyncFile(t, root, "Clips/silent.mp4", fileType+mp4Box("moov", mp4Track("vide")))
	writeSyncFile(t, root, "song.mp4", fileType+largeMedia+mp4Box("moov", mp4Track("soun")))
	writeSyncFile(t, root, "damaged.mp4", "\xff\xff\xff\xffmoov")
	writeSyncFile(t, root, "looping.mp4", "\x00\x00\x00\x00moov")

	scan, err := ScanFolder(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Clips/silent.mp4", "film.MP4"}; !slices.Equal(scan.Videos, want) {
		t.Errorf("videos %v, want %v", scan.Videos, want)
	}
	if got, want := relativePaths(scan.Files), []string{"damaged.mp4", "looping.mp4", "song.mp4"}; !slices.Equal(got, want) {
		t.Errorf("songs %v, want %v", got, want)
	}
}
