package audio

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseStats(t *testing.T) {
	block := func(c int, mean, min, max string) string {
		return fmt.Sprintf("[Parsed_astats_1 @ 0] Channel: %d\n[Parsed_astats_1 @ 0] DC offset: %s\n[Parsed_astats_1 @ 0] Min level: %s\n[Parsed_astats_1 @ 0] Max level: %s\n", c, mean, min, max)
	}
	good := block(1, "0.1", "-0.2", "0.4") + block(2, "0", "0", "0") + "[Parsed_astats_1 @ 0] Overall\n[Parsed_astats_1 @ 0] Number of samples: 100\n"
	stats, err := parseStats(block(1, "0", "-1", "1") + good)
	if err != nil || stats[0].mean != 0.1 || stats[1].max != 0 {
		t.Fatalf("final stereo/silence stats: %+v, %v", stats, err)
	}
	for _, bad := range []string{"", block(1, "0", "0", "0"), strings.Replace(good, "0.1", "NaN", 1), strings.Replace(good, "100", "0", 1), strings.Replace(good, "0.1", "broken", 1)} {
		if _, err := parseStats(bad); err == nil {
			t.Errorf("accepted malformed/missing statistics %q", bad)
		}
	}
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("RBV_REQUIRE_FFMPEG") == "1" {
				t.Fatal(err)
			}
			t.Skip(tool + " not installed")
		}
	}
	if err := CheckTools(); err != nil {
		t.Fatal(err)
	}
}

func TestFFmpegProcessing(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	input := filepath.Join(dir, "input.wav")
	// Unequal stereo amplitudes and offsets, including a nonzero final sample.
	if _, err := command(context.Background(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "aevalsrc=0.2+0.4*sin(2*PI*440*t)|-0.1+0.1*sin(2*PI*440*t):s=44100:d=1", "-c:a", "pcm_f32le", input); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "live.wav")
	filter, err := programmeFilter(context.Background(), input, input, true)
	if err != nil {
		t.Fatal(err)
	}
	testRenderPCM(t, input, live, filter)
	s, err := analyze(context.Background(), live)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range s {
		if math.Abs(c.mean) > 2e-6 {
			t.Errorf("DC not removed: %+v", s)
		}
	}
	if math.Abs(s[0].max-math.Pow(10, -0.3/20)) > 2e-5 || math.Abs(s[1].max/s[0].max-0.25) > 2e-5 {
		t.Errorf("live peak/stereo gain: %+v", s)
	}
	prerecord := filepath.Join(dir, "prerecord.wav")
	compressed := filepath.Join(dir, "compressed.wav")
	filter, err = programmeFilter(context.Background(), input, compressed, false)
	if err != nil {
		t.Fatal(err)
	}
	testRenderPCM(t, compressed, prerecord, filter)
	s, err = analyze(context.Background(), prerecord)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range s {
		if math.Max(math.Abs(c.min), math.Abs(c.max)) > 0.63096 || c.samples != 44100 {
			t.Errorf("prerecord ceiling/duration: %+v", s)
		}
	}
	// A DC jingle makes prepend order distinguishable from the DC-corrected programme.
	jingle := filepath.Join(dir, "jingle.wav")
	if _, err := command(context.Background(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "aevalsrc=0.1:s=32000:d=0.25", "-c:a", "pcm_f32le", jingle); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "out.mp3")
	if err := Process(context.Background(), input, output, true, "Test Artist", []string{jingle}); err != nil {
		t.Fatal(err)
	}
	out, err := command(context.Background(), "ffmpeg", "-v", "info", "-i", output, "-af", "atrim=start=0.05:end=0.15,"+stereo+","+statistics, "-f", "null", "-")
	if err != nil {
		t.Fatal(err)
	}
	first, err := parseStats(out)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(first[0].mean) < 0.05 {
		t.Errorf("jingle not first: %+v", first)
	}
	duration, _, err := probeAudio(context.Background(), output)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(duration-1.25) > 0.06 {
		t.Errorf("combined duration: %g", duration)
	}
}

func testRenderPCM(t *testing.T, input, output, filter string) {
	t.Helper()
	if _, err := ffmpeg(t.Context(), "error", "-y", "-i", input, "-map", "0:a:0", "-vn",
		"-af", filter, "-c:a", "pcm_f32le", "-rf64", "auto", output); err != nil {
		t.Fatal(err)
	}
}

func TestFFmpegMatchesWAVPipeline(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	input, jingle := filepath.Join(dir, "input.wav"), filepath.Join(dir, "jingle.wav")
	for _, src := range []struct{ path, graph string }{
		{input, "aevalsrc=0.13+0.67*sin(2*PI*110*t)|-0.12+0.33*sin(2*PI*442*t):s=48000:d=1.13"},
		{jingle, "aevalsrc=0.16+0.04*sin(2*PI*330*t):s=32000:d=0.19"},
	} {
		if _, err := ffmpeg(t.Context(), "error", "-f", "lavfi", "-i", src.graph, "-c:a", "pcm_f32le", src.path); err != nil {
			t.Fatal(err)
		}
	}
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			// Render the former stages separately to exercise their float32 boundaries.
			programme, prepared := filepath.Join(dir, "programme.wav"), input
			if !live {
				prepared = filepath.Join(dir, "old-compressed.wav")
				testRenderPCM(t, input, prepared, stereo+","+compressor)
			}
			stats, err := analyze(t.Context(), prepared)
			if err != nil {
				t.Fatal(err)
			}
			filter := prerecordFilter(stats)
			if live {
				filter = stereo + "," + liveFilter(stats)
			}
			testRenderPCM(t, prepared, programme, filter)
			duration, bitrate, err := probeAudio(t.Context(), input)
			if err != nil {
				t.Fatal(err)
			}
			for _, jingles := range [][]string{nil, {jingle}} {
				t.Run(fmt.Sprintf("jingle=%t", len(jingles) > 0), func(t *testing.T) {
					reference := filepath.Join(dir, "reference.mp3")
					filter := "anull"
					if len(jingles) > 0 {
						filter = stereo
					}
					if err := encodeMP3(t.Context(), programme, filter, reference, "Test Artist", bitrateToK(bitrate, duration), jingles); err != nil {
						t.Fatal(err)
					}
					output := filepath.Join(dir, "output.mp3")
					if err := Process(t.Context(), input, output, live, "Test Artist", jingles); err != nil {
						t.Fatal(err)
					}
					want, err := os.ReadFile(reference)
					if err != nil {
						t.Fatal(err)
					}
					got, err := os.ReadFile(output)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(got, want) {
						t.Fatal("direct encode differs from the WAV pipeline")
					}
				})
			}
		})
	}
}

func TestFFmpegKeepsJingleStableAcrossRenders(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	input := filepath.Join(dir, "input.wav")
	jingles := []string{filepath.Join(dir, "jingle-01.wav"), filepath.Join(dir, "jingle-02.wav")}
	for i, path := range append([]string{input}, jingles...) {
		source := fmt.Sprintf("sine=frequency=%d:sample_rate=44100:duration=0.25", 310+160*i)
		if _, err := ffmpeg(t.Context(), "error", "-f", "lavfi", "-i", source, "-c:a", "pcm_f32le", path); err != nil {
			t.Fatal(err)
		}
	}
	const artist = "Test Artist"
	output := filepath.Join(dir, "output.mp3")
	if err := Process(t.Context(), input, output, true, artist, []string{selectJingle(artist, jingles)}); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if err := Process(t.Context(), input, output, true, artist, jingles); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("independent render selected a different jingle")
		}
	}
}

func TestFFmpegRejectsDecodeErrors(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	input, broken := filepath.Join(dir, "input.mp3"), filepath.Join(dir, "broken.mp3")
	if _, err := ffmpeg(t.Context(), "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=5",
		"-c:a", "libmp3lame", "-b:a", "128k", input); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	mid := len(good) / 2
	if err := os.WriteFile(broken, append(good[:mid], good[mid+6000:]...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, programme string
		live            bool
		jingles         []string
	}{
		{"live programme", broken, true, nil},
		{"prerecord programme", broken, false, nil},
		{"jingle", input, false, []string{broken}},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := filepath.Join(dir, "output.mp3")
			sentinel := []byte("previous successful output")
			if err := os.WriteFile(output, sentinel, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := Process(t.Context(), test.programme, output, test.live, "Test Artist", test.jingles); err == nil || !strings.Contains(err.Error(), "ffmpeg failed") {
				t.Fatalf("expected a decoding error, got %v", err)
			}
			got, err := os.ReadFile(output)
			if err != nil || !bytes.Equal(got, sentinel) {
				t.Fatalf("previous output changed: %q, %v", got, err)
			}
			for _, pattern := range []string{"rbv-audio-*", ".rbv-*.mp3"} {
				if matches, err := filepath.Glob(filepath.Join(dir, pattern)); err != nil || len(matches) != 0 {
					t.Fatalf("temporary files remain: %v, %v", matches, err)
				}
			}
		})
	}
}
