//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Настоящие yt-dlp и ffmpeg, все данные создаются на месте.
func TestMissingFragment(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "color=size=128x72:duration=3",
		"-f", "lavfi", "-i", "anullsrc=d=3", "-c:v", "libx264", "-g", "25", "-c:a", "aac",
		"-f", "hls", "-hls_time", "1", "-hls_playlist_type", "vod", "list.m3u8")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("создание видео: %v %s", err, out)
	}
	s := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer s.Close()
	old := downloadDir
	downloadDir = t.TempDir()
	t.Cleanup(func() { downloadDir = old })
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	url := s.URL + "/list.m3u8"
	r, err := downloadVideoFormats(ctx, url, nil, "")
	if err != nil || r.duration != 3*time.Second {
		t.Fatalf("целое видео: %+v %v", r, err)
	}
	removeDownloadDir(filepath.Dir(r.filePath))
	if err := os.Remove(filepath.Join(dir, "list1.ts")); err != nil {
		t.Fatal(err)
	}
	r, err = downloadVideoFormats(ctx, url, nil, "")
	var ytErr *ytDlpUserError
	if r != nil || !errors.As(err, &ytErr) || (!strings.Contains(ytErr.msg, "fragment") && !strings.Contains(ytErr.msg, "404")) {
		t.Fatalf("пропуск среднего фрагмента: %+v %v", r, err)
	}
}

func TestUnknownContentLength(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.(http.Flusher).Flush()
		block := make([]byte, 1<<20)
		for range maxFileSizeMB + 2 {
			if _, err := w.Write(block); err != nil {
				return
			}
		}
		// Без контроля размера загрузчик будет ждать конца ответа до таймаута.
		<-r.Context().Done()
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	args := append(ytDlpArgs(dir, "res:720", false), "--", s.URL+"/video.mp4")
	out, err := runYtDlpDownload(ctx, dir, args, nil)
	if !errors.Is(err, errVideoTooLarge) || ctx.Err() != nil {
		t.Fatalf("не остановлена загрузка: %v %s", err, out)
	}
}

func TestOversizedSplitFallback(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/small.mp4" {
			t.Errorf("запрошена лишняя дорожка %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, "video")
	}))
	defer s.Close()
	for _, tc := range []struct {
		name, size string
		last       bool
	}{
		{"известный размер", "57671680", false},
		{"неизвестный размер", "null", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(t.TempDir(), "source.json")
			info := fmt.Sprintf(`{"id":"test","title":"%s","extractor":"generic","extractor_key":"Generic","webpage_url":"%s","formats":[
				{"format_id":"split","url":"%[2]s/big.mp4","ext":"mp4","width":1280,"height":720,"vcodec":"avc1.42","acodec":"none","filesize":%[3]s},
				{"format_id":"audio","url":"%[2]s/audio.m4a","ext":"m4a","vcodec":"none","acodec":"aac"},
				{"format_id":"small","url":"%[2]s/small.mp4","ext":"mp4","width":640,"height":360,"vcodec":"avc1.42","acodec":"aac","filesize":5}]}`, strings.Repeat("😀", 90), s.URL, tc.size)
			if err := os.WriteFile(src, []byte(info), 0600); err != nil {
				t.Fatal(err)
			}
			args := append(ytDlpArgs(dir, "res:720", tc.last), "--load-info-json", src)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if out, err := runYtDlpDownload(ctx, dir, args, nil); err != nil {
				t.Fatalf("выбор формата: %v %s", err, out)
			}
			r, size, err := readDownloadResult(dir)
			if err != nil || r.height != 360 || size != 5 {
				t.Fatalf("готовый MP4: %+v %v", r, err)
			}
			if name := filepath.Base(r.filePath); len(name) > 184 || !utf8.ValidString(name) {
				t.Fatalf("длинное имя: %q", name)
			}
		})
	}
}
