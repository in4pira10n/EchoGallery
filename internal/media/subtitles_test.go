package media

import (
	"context"
	"strings"
	"testing"
)

func TestProbeSubtitleTracksKeepsOnlySubRipAndUsesSubtitleOrdinals(t *testing.T) {
	tracks, err := probeSubtitleTracksWithRunner(context.Background(), "clip.mp4", func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"streams":[{"codec_name":"subrip","tags":{"language":"zh","title":"中文"},"disposition":{"default":1}},{"codec_name":"ass","tags":{"language":"en"}},{"codec_name":"subrip","tags":{"language":"ja"}}]}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 2 || tracks[0].Index != 0 || tracks[1].Index != 2 || !tracks[0].Default || tracks[1].Language != "ja" {
		t.Fatalf("unexpected tracks: %+v", tracks)
	}
}

func TestPositionWebVTTCuesPreservesTextAndMovesCueLine(t *testing.T) {
	input := []byte("WEBVTT\n\nchapter\n00:00:01.000 --> 00:00:02.000 line:88 align:center\nHello, world\n\n00:00:03.000 --> 00:00:04.000\nSecond cue\n")
	got := string(PositionWebVTTCues(input, 20))
	if !strings.Contains(got, "00:00:01.000 --> 00:00:02.000 align:center line:80%,end") {
		t.Fatalf("first cue position not normalized: %q", got)
	}
	if !strings.Contains(got, "00:00:03.000 --> 00:00:04.000 line:80%,end") {
		t.Fatalf("second cue position missing: %q", got)
	}
	if !strings.Contains(got, "Hello, world") || !strings.Contains(got, "Second cue") {
		t.Fatalf("cue text changed: %q", got)
	}
}

func TestPositionWebVTTCuesSupportsLongHoursAndZeroOffset(t *testing.T) {
	input := []byte("WEBVTT\n\n100:00:01.000 --> 100:00:02.000\nLong video\n")
	got := string(PositionWebVTTCues(input, 0))
	if !strings.Contains(got, "100:00:01.000 --> 100:00:02.000 line:100%,end") {
		t.Fatalf("long-hour cue position missing: %q", got)
	}
}
