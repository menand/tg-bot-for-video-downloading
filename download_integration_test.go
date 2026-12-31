//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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
	useTempDownloadDir(t)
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

	// В старшем качестве по-прежнему нет list1.ts, младшему достаточно list0.ts.
	const master = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=400000,RESOLUTION=128x72
low.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=640x360
list.m3u8
`
	const low = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nlist0.ts\n#EXT-X-ENDLIST\n"
	for name, body := range map[string]string{"master.m3u8": master, "low.m3u8": low} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err = downloadVideoFormats(ctx, s.URL+"/master.m3u8", nil, "")
	if err != nil || r.height != 72 || r.duration != time.Second {
		t.Fatalf("запасное качество после 404 на фрагменте: %+v %v", r, err)
	}
}

func TestUnknownContentLength(t *testing.T) {
	var transfers atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.(http.Flusher).Flush()
		block := make([]byte, 1<<20)
		for i := range maxFileSizeMB + 2 {
			// Не считаем короткий запрос yt-dlp для определения типа файла.
			if i == 32 {
				transfers.Add(1)
			}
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
	useTempDownloadDir(t)
	_, err := downloadVideoFormats(ctx, s.URL+"/video.mp4", nil, "")
	if !errors.Is(err, errVideoTooLarge) || ctx.Err() != nil {
		t.Fatalf("не остановлена загрузка: %v", err)
	}
	if transfers.Load() != 1 {
		t.Fatalf("загрузок единственного формата: %d", transfers.Load())
	}
}

func TestInvalidVideo(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		fmt.Fprint(w, "invalid video data")
	}))
	defer s.Close()
	useTempDownloadDir(t)
	r, err := downloadVideoFormats(t.Context(), s.URL+"/small.mp4", nil, "")
	if r != nil || !errors.Is(err, errInvalidVideo) {
		t.Fatalf("повреждённое видео: %+v %v", r, err)
	}
}

func TestStillImageAsVideo(t *testing.T) {
	for _, codec := range []string{"mjpeg", "png"} {
		t.Run(codec, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i",
				"color=size=128x72", "-frames:v", "1", "-c:v", codec, "-threads", "1", "-f", "image2pipe", "-")
			data, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				w.Write(data)
			}))
			defer s.Close()
			useTempDownloadDir(t)
			r, err := downloadVideoFormats(t.Context(), s.URL+"/preview.mp4", nil, "")
			if r != nil || !errors.Is(err, errInvalidVideo) {
				t.Fatalf("одиночное изображение: %+v, %v", r, err)
			}
		})
	}
}

func TestTruncatedVideo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.mp4")
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i",
		"color=size=128x72:duration=1", "-c:v", "libx264", "-movflags", "+faststart", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("создание видео: %v %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Проверяем и обрыв после первых пакетов, и заголовок без данных.
	offset := bytes.Index(data, []byte("mdat"))
	if offset < 0 {
		t.Fatal("в MP4 нет блока mdat")
	}
	out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-read_intervals", "%+#2",
		"-show_entries", "packet=pos", "-of", "csv=p=0", path).Output()
	positions := strings.Fields(string(out))
	if err != nil || len(positions) != 2 {
		t.Fatalf("позиции пакетов: %q, %v", out, err)
	}
	second, err := strconv.Atoi(positions[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{offset + 4 + (len(data)-offset-4)*3/4, second, offset + 4} {
		if err := os.Truncate(path, int64(size)); err != nil {
			t.Fatal(err)
		}
		if err := probeVideo(t.Context(), &downloadResult{filePath: path}); !errors.Is(err, errInvalidVideo) {
			t.Fatalf("обрыв на %d байтах: %v", size, err)
		}
	}
}

func TestCorruptVideoWithMetadata(t *testing.T) {
	path := os.Getenv("PATH")
	stubDownloader(t, `
case "$args" in
 *res:720*)
    printf '137\n136\n' > format.txt
    echo broken > video.mp4
    printf '{"filepath":"%s/video.mp4","duration":10,"width":1280,"height":720}' "$PWD" > result.json;;
 *'bv[format_id!="137"]'*res:480*)
    ffmpeg -loglevel error -f lavfi -i color=size=640x480:duration=1 -c:v libx264 video.mp4
    printf '{"filepath":"%s/video.mp4","width":640,"height":480}' "$PWD" > result.json;;
 *) exit 1;;
esac`)
	t.Setenv("PATH", path) // Проверяем оба файла настоящим ffprobe.
	r, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
	if err != nil || r.height != 480 || r.duration != time.Second {
		t.Fatalf("пропущен исправный вариант: %+v %v", r, err)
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
		name, size, excluded string
		last                 bool
	}{
		{"известный размер", "57671680", "", false},
		{"неизвестный размер", "null", "", true},
		{"проверенный формат", "null", `[format_id!="split"]`, false},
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
			args := append(ytDlpArgs(dir, "res:720", tc.last, tc.excluded), "--load-info-json", src)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if out, err := runYtDlpDownload(ctx, dir, args, nil); err != nil {
				t.Fatalf("выбор формата: %v %s", err, out)
			}
			data, err := os.ReadFile(filepath.Join(dir, "format.txt"))
			if err != nil || !strings.HasPrefix(string(data), "small\n") || len(strings.Fields(string(data))) != 2 {
				t.Fatalf("не удалось определить выбранный формат и наличие альтернатив: %q, %v", data, err)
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

// Оба видео ниже 480p. Без исключения первого формата yt-dlp снова выберет 360p.
func TestSplitFormatLadder(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "color=size=320x240:duration=1",
		"-f", "lavfi", "-i", "anullsrc=d=1", "-map", "0:v", "-c:v", "libx264", "video.mp4", "-map", "1:a", "-c:a", "aac", "audio.m4a")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("создание дорожек: %v %s", err, out)
	}
	const manifest = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT1S">
<Period duration="PT1S">
<AdaptationSet mimeType="video/mp4" codecs="avc1.42c01e">
%s
<Representation id="small" width="320" height="240" bandwidth="200000"><BaseURL>video.mp4</BaseURL></Representation>
</AdaptationSet>
<AdaptationSet mimeType="audio/mp4" codecs="mp4a.40.2">
%s
<Representation id="audio" bandwidth="64000"><BaseURL>audio.m4a</BaseURL></Representation>
</AdaptationSet>
</Period></MPD>`
	useTempDownloadDir(t)
	const bigVideo = `<Representation id="large" width="640" height="360" bandwidth="600000"><BaseURL>large.mp4</BaseURL></Representation>`
	const bigAudio = `<Representation id="audio@192" bandwidth="192000"><BaseURL>large.mp4</BaseURL></Representation>`
	for _, tc := range []struct {
		name, video, audio   string
		wantVideo, wantAudio int32
	}{
		{"превышение размера", bigVideo, "", 1, 2},
		{"отказ видео", bigVideo, "", 1, 1},
		{"видео удалено", bigVideo, "", 1, 1},
		{"отказ звука", "", bigAudio, 2, 1},
		{"повреждённое видео", bigVideo, "", 1, 2},
		{"повреждённый звук", "", bigAudio, 2, 1},
		{"слишком большой звук", "", bigAudio, 2, 1},
		{"звук без Content-Length", "", bigAudio, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Настоящая дорожка, которую ffmpeg может склеить между проверками размера.
			high := filepath.Join(dir, "high.m4a")
			if tc.name == "звук без Content-Length" {
				cmd := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i",
					"anoisesrc=d=110:r=192000:seed=1", "-c:a", "alac", high)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("создание звука: %v %s", err, out)
				}
			}
			var large, small, audio atomic.Int32
			mpd := fmt.Sprintf(manifest, tc.video, tc.audio)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/list.mpd":
					w.Header().Set("Content-Type", "application/dash+xml")
					fmt.Fprint(w, mpd)
				case "/large.mp4":
					large.Add(1)
					if tc.name == "видео удалено" {
						http.NotFound(w, r)
						return
					}
					if tc.name == "отказ видео" || tc.name == "отказ звука" {
						http.Error(w, "Forbidden", http.StatusForbidden)
						return
					}
					if tc.name == "звук без Content-Length" {
						f, err := os.Open(high)
						if err != nil {
							t.Error(err)
							return
						}
						defer f.Close()
						w.Header().Set("Content-Type", "audio/mp4")
						w.(http.Flusher).Flush()
						io.Copy(w, f)
						return
					}
					if tc.name != "повреждённое видео" && tc.name != "повреждённый звук" {
						w.Header().Set("Content-Length", fmt.Sprint(maxFileSize+1))
						w.WriteHeader(http.StatusOK)
						return
					}
					fmt.Fprint(w, "not a video")
				case "/video.mp4":
					small.Add(1)
					http.ServeFile(w, r, filepath.Join(dir, "video.mp4"))
				case "/audio.m4a":
					audio.Add(1)
					http.ServeFile(w, r, filepath.Join(dir, "audio.m4a"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			r, err := downloadVideoFormats(ctx, s.URL+"/list.mpd", nil, "")
			t.Logf("дорожки: большая %d, маленькая %d, звук %d", large.Load(), small.Load(), audio.Load())
			if err != nil || r.height != 240 || large.Load() != 1 || small.Load() != tc.wantVideo || audio.Load() != tc.wantAudio {
				t.Fatalf("результат: %+v %v", r, err)
			}
			files, err := os.ReadDir(filepath.Dir(r.filePath))
			if err != nil || len(files) != 1 || files[0].Name() != filepath.Base(r.filePath) {
				t.Fatalf("перед отправкой должен остаться только готовый файл: %v, %v", files, err)
			}
			removeDownloadDir(filepath.Dir(r.filePath))
		})
	}
}
