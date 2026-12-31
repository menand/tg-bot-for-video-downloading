package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

func TestInstagramLoginRetryURL(t *testing.T) {
	const emptyMedia = "[Instagram] abc: Instagram sent an empty media response."
	const want = "https://www.instagram.com/reel/abc/"
	for _, tc := range []struct {
		name, link, message, want string
	}{
		{"ссылка с телефона", "https://instagram.com/reel/abc/?igsh=xyz", emptyMedia, want},
		{"требуется вход", want, "[Instagram] abc: login required", want},
		{"страница входа", want, "[Instagram] abc: The webpage request was redirected to the login page. You have exceeded the rate-limit for accessing posts anonymously", want},
		{"только подписчики", want, "[Instagram] abc: This content is only available for registered users who follow this account", want},
		{"доступ ограничен", want, "[Instagram] abc: Restricted Video. Use --cookies for the authentication", want},
		{"чужой домен", "https://instagram.com.example.org/reel/abc/", emptyMedia, ""},
		{"другой порт", "https://instagram.com:8443/reel/abc/", emptyMedia, ""},
		{"учётные данные в ссылке", "https://name@instagram.com/reel/abc/", emptyMedia, ""},
		{"несанкционированный путь", "https://instagram.com/accounts/login/", emptyMedia, ""},
		{"незащищённая ссылка", "http://instagram.com/reel/abc/", emptyMedia, ""},
		{"ошибка другого сайта", want, "[generic] abc: login required", ""},
		{"ошибка формата", want, "[Instagram] abc: requested format is not available", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := instagramLoginRetryURL(tc.link, tc.message); got != tc.want {
				t.Fatalf("адрес повтора = %q, ожидался %q", got, tc.want)
			}
		})
	}
}

func TestInstagramSession(t *testing.T) {
	admin, lookup, attempts, errs := adminChatID, lookupNetIP, statsAttempts, statsErrors
	t.Cleanup(func() { adminChatID, lookupNetIP, statsAttempts, statsErrors = admin, lookup, attempts, errs })
	adminChatID = 42
	lookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	original := filepath.Join(t.TempDir(), "session")
	if err := os.WriteFile(original, []byte("тест"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INSTAGRAM_COOKIES_FILE", original)
	for _, tc := range []struct {
		uid, chat int64
		tries     int
	}{{11, 11, 1}, {42, -77, 1}, {42, 42, 2}} {
		t.Run(fmt.Sprint(tc.chat), func(t *testing.T) {
			stubDownloader(t, `
echo try >> ../tries
while [ "$1" != "--" ] && [ "$1" != "--cookies" ]; do shift; done
if [ "$1" = "--" ]; then
    echo 'ERROR: [Instagram] abc: login required' >&2
    exit 1
fi
echo "$2" > ../copy
[ "$(cat "$2")" = тест ]
echo changed > "$2"
`+completeDownload)
			sent := false
			b := testBot(t, func(r *http.Request) string {
				if filepath.Base(r.URL.Path) == "sendVideo" {
					sent = true
				}
				return ""
			})
			handleVideoURL(t.Context(), b, tc.chat, tc.uid, "тест", "https://instagram.com/reel/abc/")
			if tc.uid != adminChatID {
				deliverOwnerNotice(t, b)
			}
			tries, err := os.ReadFile(filepath.Join(downloadDir, "tries"))
			if err != nil || sent != (tc.tries == 2) || string(tries) != strings.Repeat("try\n", tc.tries) {
				t.Fatalf("попытки %q, отправка %v, ошибка %v", tries, sent, err)
			}
			data, err := os.ReadFile(original)
			if err != nil || string(data) != "тест" {
				t.Fatal("изменён оригинал сессии")
			}
			path, err := os.ReadFile(filepath.Join(downloadDir, "copy"))
			if tc.tries == 1 {
				if !os.IsNotExist(err) {
					t.Fatal("передана сессия без разрешения")
				}
				return
			}
			if err != nil || len(path) == 0 {
				t.Fatal("нет копии сессии")
			}
			if _, err := os.Stat(strings.TrimSpace(string(path))); !os.IsNotExist(err) {
				t.Fatal("копия сессии осталась на диске")
			}
		})
	}
}

func TestTruncateUTF8(t *testing.T) {
	cases := []struct {
		s    string
		max  int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello world", 5, "hello"},
		{"", 5, ""},
		{strings.Repeat("я", 10), 7, strings.Repeat("я", 3)}, // 7 байт — середина 4-й буквы
		{strings.Repeat("👍", 3), 6, "👍"},                     // 6 байт — середина 2-го эмодзи
		{strings.Repeat("я", 5), 10, strings.Repeat("я", 5)}, // ровно по границе
	}
	for _, c := range cases {
		got := truncateUTF8(c.s, c.max)
		if got != c.want {
			t.Errorf("truncateUTF8(%q, %d) = %q, want %q", c.s, c.max, got, c.want)
		}
		if len(got) > c.max {
			t.Errorf("truncateUTF8(%q, %d): длина %d больше лимита", c.s, c.max, len(got))
		}
		if !utf8.ValidString(got) {
			t.Errorf("truncateUTF8(%q, %d) = %q: невалидный UTF-8", c.s, c.max, got)
		}
	}
}

func TestTruncateStr(t *testing.T) {
	if got := truncateStr("short", 10); got != "short" {
		t.Errorf("got %q", got)
	}
	got := truncateStr(strings.Repeat("я", 300), 500)
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Errorf("got %q: ожидался валидный UTF-8 с многоточием", got)
	}
}

func TestExtractFirstURL(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"смотри (https://youtu.be/abc).", "https://youtu.be/abc"},
		{"http://a.b/c?d=e дальше текст", "http://a.b/c?d=e"},
		{"ссылок нет", ""},
		{"https://vk.com/video-1_2", "https://vk.com/video-1_2"},
		{"(https://example.org/a_(b)).", "https://example.org/a_(b)"},
		{"https://example.org/a_(b)", "https://example.org/a_(b)"},
		{"https://example.org/1\u00a0текст", "https://example.org/1"},
		{"Смотри «HTTPS://example.org/AbC».", "https://example.org/AbC"},
		{"Смотри («HTTPS://example.org/a»).", "https://example.org/a"},
		{"«(https://example.org/a_(b))»", "https://example.org/a_(b)"},
		{"«“https://example.org/a!”»", "https://example.org/a!"},
		{"“Http://example.org/a”", "http://example.org/a"},
		{"https://example.org/a'", "https://example.org/a'"},
	}
	for _, c := range cases {
		if got := extractFirstURL(c.text); got != c.want {
			t.Errorf("extractFirstURL(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestIsTransientErr(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("read tcp 1.2.3.4:443: connection reset by peer"), true},
		{errors.New("unexpected EOF"), true},
		{fmt.Errorf("запрос: %w", context.DeadlineExceeded), true},
		{context.Canceled, false},
		{errors.New("Requested format is not available"), false},
	}
	for _, c := range cases {
		if got := isTransientErr(c.err); got != c.want {
			t.Errorf("isTransientErr(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestFormatFileSize(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1 KB"},
		{1536, "1.5 KB"},
		{50 * 1024 * 1024, "50 MB"},
		{1 << 40, "1 TB"},
	}
	for _, c := range cases {
		if got := formatFileSize(c.n); got != c.want {
			t.Errorf("formatFileSize(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		d            time.Duration
		want, uptime string
	}{
		{0, "0:00", "0с"},
		{time.Minute - 501*time.Millisecond, "0:59", "59с"},
		{time.Minute - 500*time.Millisecond, "1:00", "1м 0с"},
		{65 * time.Second, "1:05", "1м 5с"},
		{time.Hour - 500*time.Millisecond, "1:00:00", "1ч 0м"},
		{3661 * time.Second, "1:01:01", "1ч 1м"},
	}
	for _, c := range cases {
		if got := formatDuration(c.d); got != c.want {
			t.Errorf("formatDuration(%v) = %q, want %q", c.d, got, c.want)
		}
		if got := formatUptimeShort(c.d); got != c.uptime {
			t.Errorf("formatUptimeShort(%v) = %q, ожидалось %q", c.d, got, c.uptime)
		}
	}
}

func TestDownloadNotifyText(t *testing.T) {
	text := downloadNotifyText(
		"Пользователь: Имя - Иван Петров, id - 42, nick - @ivan",
		"https://example.com/video",
		"ролик.mp4",
		5*1024*1024,
		65*time.Second,
	)
	for _, want := range []string{
		"Пользователь: Имя - Иван Петров, id - 42, nick - @ivan",
		"https://example.com/video",
		"ролик.mp4",
		"5 MB",
		"1:05",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("downloadNotifyText: нет %q в %q", want, text)
		}
	}
}

func TestDownloadFailNotifyText(t *testing.T) {
	text := downloadFailNotifyText(
		"Пользователь: Имя - Иван Петров, id - 42, nick - @ivan",
		"https://example.com/video",
		"приватное видео",
	)
	for _, want := range []string{
		"Не удалось скачать",
		"Пользователь: Имя - Иван Петров, id - 42, nick - @ivan",
		"https://example.com/video",
		"приватное видео",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("downloadFailNotifyText: нет %q в %q", want, text)
		}
	}
}

func TestSanitizeNotifyText(t *testing.T) {
	in := "обычный текст\u2028строка\u202E\u2066подмена\x00\u200F"
	got := sanitizeNotifyText(in)
	for _, bad := range []rune{'\u2028', '\u2029', '\u202A', '\u202B', '\u202C', '\u202D', '\u202E', '\u2066', '\u2067', '\u2068', '\u2069', '\x00', '\u200E', '\u200F'} {
		if strings.ContainsRune(got, bad) {
			t.Errorf("sanitizeNotifyText: символ %U остался в %q", bad, got)
		}
	}
	if !strings.Contains(got, "обычный текст") {
		t.Errorf("sanitizeNotifyText: обычный текст испорчен: %q", got)
	}
}

func TestSuccessRate(t *testing.T) {
	cases := []struct {
		dl, errs, want int64
	}{
		{0, 0, 100},
		{10, 3, 70},
		{3, 3, 0},
	}
	for _, c := range cases {
		if got := successRate(c.dl, c.errs); got != c.want {
			t.Errorf("successRate(%d, %d) = %d, want %d", c.dl, c.errs, got, c.want)
		}
	}
}

func TestUserAllowed(t *testing.T) {
	oldAdmin, oldAllowed := adminChatID, allowedUserIDs
	t.Cleanup(func() { adminChatID, allowedUserIDs = oldAdmin, oldAllowed })

	adminChatID = 0
	allowedUserIDs = parseAllowedUserIDs("")
	if !userAllowed(42) {
		t.Error("без белого списка должно быть разрешено всем")
	}

	allowedUserIDs = parseAllowedUserIDs("0,-77,abc")
	if allowedUserIDs == nil || len(allowedUserIDs) != 0 || userAllowed(0) || userAllowed(42) {
		t.Error("заданный, но пустой белый список должен закрывать доступ (fail closed)")
	}

	allowedUserIDs = parseAllowedUserIDs("0, 5, -77")
	if !userAllowed(5) {
		t.Error("пользователь из списка должен быть разрешён")
	}
	if userAllowed(6) {
		t.Error("пользователь не из списка должен быть отклонён")
	}
	if userAllowed(0) {
		t.Error("неизвестный отправитель (id=0) должен быть отклонён")
	}

	adminChatID = 7
	if !userAllowed(7) {
		t.Error("админ должен быть разрешён даже вне списка")
	}
}

func TestLineWriter(t *testing.T) {
	var lines []string
	lw := &lineWriter{emit: func(s string) { lines = append(lines, s) }}

	lw.Write([]byte("PROG:1|2|3|4\npar"))
	lw.Write([]byte("tial\r\nrest"))
	lw.flush()

	want := []string{"PROG:1|2|3|4", "partial", "rest"}
	if len(lines) != len(want) {
		t.Fatalf("получено %d строк (%q), ожидалось %d", len(lines), lines, len(want))
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("строка %d = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestRotatingLogRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.log")
	w, err := newRotatingLogWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	var orig bytes.Buffer
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&orig, "line %03d\n", i)
	}
	if _, err := w.Write(orig.Bytes()); err != nil {
		t.Fatal(err)
	}

	if err := w.rotateLocked(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 || len(data) > orig.Len()/2+16 {
		t.Errorf("после ротации осталось %d байт из %d, ожидалась примерно половина", len(data), orig.Len())
	}
	if !bytes.HasSuffix(orig.Bytes(), data) {
		t.Error("после ротации содержимое должно быть суффиксом исходного")
	}
	if !bytes.HasPrefix(data, []byte("line ")) {
		t.Errorf("после ротации файл должен начинаться с границы строки, получено %q", data[:min(8, len(data))])
	}

	if _, err := w.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	data2, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(data2, []byte("after\n")) {
		t.Error("запись после ротации должна добавляться в конец файла")
	}
}

func TestFindSourceURL(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			"vk: embedUrl в JSON страницы",
			`{"player":{"embedUrl":"https://vkvideo.ru/video_ext.php?autoplay=1&hash=235ad9a4ddaf1bec&id=456355914&loop=0&oid=-223170978","videoUrl":"http://vk.com/video-223170978_456355914"}}`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"vk: HTML-энтити и обратный порядок параметров",
			`<iframe src="//vkvideo.ru/video_ext.php?oid=-223170978&amp;hash=235ad9a4ddaf1bec&amp;id=456355914"></iframe>`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"vk: percent-кодированный src вложенного iframe",
			`<iframe src="//yastatic.net/video-player/pages-common/vk/vk.html#html=%3Ciframe%20src%3D%22https%3A%2F%2Fvkvideo.ru%2Fvideo_ext.php%3Fautoplay%3D1%26hash%3D235ad9a4ddaf1bec%26id%3D456355914%26loop%3D0%26oid%3D-223170978%22%3E"></iframe>`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"vk: битый percent в CSS не мешает раскодировать ссылку",
			`<style>.p{width:100%;}</style><iframe src="//yastatic.net/vk/vk.html#html=%3Ciframe%20src%3D%22https%3A%2F%2Fvkvideo.ru%2Fvideo_ext.php%3Fautoplay%3D1%26hash%3D235ad9a4ddaf1bec%26id%3D456355914%26loop%3D0%26oid%3D-223170978%22%3E"></iframe>`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"vk: vk.com video_ext.php без прямой ссылки",
			`<iframe src="https://vk.com/video_ext.php?oid=-223170978&amp;id=456355914&amp;hash=abc"></iframe>`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"vk: невалидный video_ext.php не блокирует следующий",
			`<a href="https://vkvideo.ru/video_ext.php?foo=1">a</a><a href="https://vkvideo.ru/video_ext.php?oid=-223170978&id=456355914">b</a>`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"vk: прямая ссылка в счётчиках",
			`{"counters":{"duration":503},"videoUrl":"http://vk.com/video-223170978_456355914"}`,
			"https://vkvideo.ru/video-223170978_456355914",
		},
		{
			"rutube",
			`<iframe src="https://rutube.ru/video/97be0239be50dea37db4b9411b494474/?r=a"></iframe>`,
			"https://rutube.ru/video/97be0239be50dea37db4b9411b494474/",
		},
		{
			"dzen",
			`<a href="https://dzen.ru/video/watch/60f1b2c3d4e5f6a7b8c9d0e1">`,
			"https://dzen.ru/video/watch/60f1b2c3d4e5f6a7b8c9d0e1",
		},
		{
			"ok.ru",
			`<iframe src="https://ok.ru/video/1234567890123">`,
			"https://ok.ru/video/1234567890123",
		},
		{
			"youtube embed",
			`<iframe src="https://www.youtube.com/embed/dQw4w9WgXcQ?autoplay=1">`,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		},
		{
			"фрагмент после ID не меняет плеер VK",
			`<iframe src="//vk.com/video_ext.php?oid=-1&amp;id=8#t=15"></iframe><iframe src="//youtube.com/embed/abcdefghijk"></iframe>`,
			"https://vkvideo.ru/video-1_8",
		},
		{
			"битые идентификаторы VK не заслоняют другой плеер",
			`<iframe src="//vk.com/video_ext.php?oid=bad&id=8"></iframe><iframe src="//vk.com/video_ext.php?oid=-1&id=-9"></iframe><iframe src="//youtube.com/embed/abcdefghijk"></iframe>`,
			"https://www.youtube.com/watch?v=abcdefghijk",
		},
		{
			"прямые ссылки VK с нулём или лишними символами пропускаются",
			`<iframe src="//vk.com/video0_8"></iframe><iframe src="//vk.com/video-1_0"></iframe><iframe src="//vk.com/video-1_8bad"></iframe><iframe src="//vk.com/video12_34?list=abc"></iframe>`,
			"https://vkvideo.ru/video12_34",
		},
		{
			"плеер Rutube важнее рекомендации VK",
			`<iframe src="https://rutube.ru/play/embed/97be0239be50dea37db4b9411b494474/?r=a"></iframe><a href="https://vk.com/video-1_2">Ещё</a>`,
			"https://rutube.ru/video/97be0239be50dea37db4b9411b494474/",
		},
		{
			"числовой идентификатор плеера Rutube",
			`<iframe src="//rutube.ru/play/embed/123456"></iframe><a href="https://vk.com/video-1_2">Ещё</a>`,
			"https://rutube.ru/play/embed/123456",
		},
		{
			"параметр доступа Rutube с числовым ID",
			`<iframe src="//rutube.ru/play/embed/123456?autoplay=1&amp;p=test_123#t=10"></iframe>`,
			"https://rutube.ru/play/embed/123456?p=test_123",
		},
		{
			"параметр доступа Rutube с длинным ID",
			`<iframe src="//rutube.ru/play/embed/97be0239be50dea37db4b9411b494474/?p=a%2Bb%26c&amp;x=1"></iframe>`,
			"https://rutube.ru/video/97be0239be50dea37db4b9411b494474/?p=a%2Bb%26c",
		},
		{
			"параметр из фрагмента Rutube не передаётся",
			`<iframe src="//rutube.ru/play/embed/123456#?p=other"></iframe>`,
			"https://rutube.ru/play/embed/123456",
		},
		{
			"полный домен и составной ID Одноклассников",
			`<iframe src="//odnoklassniki.ru/videoembed/123-0?autoplay=1"></iframe><a href="https://vk.com/video-1_2">Ещё</a>`,
			"https://ok.ru/video/123-0",
		},
		{
			"неверные ID Одноклассников пропускаются",
			`<iframe src="//ok.ru/videoembed/123bad"></iframe><iframe src="//ok.ru/video/123-"></iframe><iframe src="//ok.ru/videoembed/456-0"></iframe>`,
			"https://ok.ru/video/456-0",
		},
		{
			"плеер Одноклассников важнее рекомендации VK",
			`<iframe src="//ok.ru/videoembed/123456"></iframe><a href="https://vk.com/video-1_2">Ещё</a>`,
			"https://ok.ru/video/123456",
		},
		{
			"плеер YouTube важнее рекомендации VK",
			`<a href="https://vk.com/video-1_2">Ещё</a><iframe src="https://youtube.com/embed/abcdefghijk"></iframe>`,
			"https://www.youtube.com/watch?v=abcdefghijk",
		},
		{
			"параметр v после списка воспроизведения",
			`<iframe src="//youtube.com/watch?list=PL123&amp;v=AbcDef_1-23"></iframe><a href="//vk.com/video-1_2">`,
			"https://www.youtube.com/watch?v=AbcDef_1-23",
		},
		{
			"закодированная часть значения list не создаёт параметр v",
			`<iframe src="//youtube.com/watch?list=P%26v%3Dabcdefghijk"></iframe><iframe src="//ok.ru/video/123"></iframe>`,
			"https://ok.ru/video/123",
		},
		{
			"запасная ссылка не получает v из другого параметра",
			`<a href="https://youtube.com/watch?list=P%26v%3Dabcdefghijk">`,
			"",
		},
		{
			"битый адрес не мешает разобрать следующую вложенную ссылку",
			`<a href="https%3A%2F%2Fexample.org%zz"></a><a href="%2F%2Fyoutu.be%2FAbcDef_1-23">`,
			"https://www.youtube.com/watch?v=AbcDef_1-23",
		},
		{
			"вложенная ссылка YouTube декодируется один раз",
			`<iframe src="//yastatic.net/player?url=https%3A%2F%2Fyoutube.com%2Fwatch%3Flist%3DP%2526v%253Dabcdefghijk%26v%3DAbcDef_1-23"></iframe>`,
			"https://www.youtube.com/watch?v=AbcDef_1-23",
		},
		{
			"короткая ссылка YouTube раньше рекомендации watch",
			`<a href="https://youtu.be/AAAAAA11111">Ролик</a><a href="https://youtube.com/watch?v=BBBBBB22222">Ещё</a>`,
			"https://www.youtube.com/watch?v=AAAAAA11111",
		},
		{
			"watch раньше короткой ссылки YouTube",
			`<a href="//youtube.com/watch?list=P&v=AAAAAA11111"></a><a href="//youtu.be/BBBBBB22222">`,
			"https://www.youtube.com/watch?v=AAAAAA11111",
		},
		{
			"регистр домена не меняет ID",
			`<iframe src="https://WWW.YOUTUBE.COM/embed/AbcDef_1-23"></iframe><a href="//vk.com/video-1_2">`,
			"https://www.youtube.com/watch?v=AbcDef_1-23",
		},
		{
			"неверное значение v и параметр во фрагменте пропускаются",
			`<iframe src="//youtube.com/watch?v=abcdefghijkX"></iframe><iframe src="//youtube.com/watch?list=P#&v=abcdefghijk"></iframe><iframe src="//OK.RU/video/123">`,
			"https://ok.ru/video/123",
		},
		{
			"источника нет",
			`<html><body>просто текст без плееров</body></html>`,
			"",
		},
		{
			"чужой домен и слишком длинный идентификатор YouTube",
			`<iframe src="//notok.ru/video/123"></iframe><iframe src="//youtube.com/embed/abcdefghijkl"></iframe>`,
			"",
		},
		{
			"экранирование JSON в адресе плеера VK",
			`{"embedUrl":"https:\/\/vk.com\/video_ext.php?oid=-1\u0026id=8"}<a href="https://ok.ru/video/1234">`,
			"https://vkvideo.ru/video-1_8",
		},
		{
			"имя сервиса в пути чужого плеера",
			`<iframe src="//example.org/cache/ok.ru/video/999"></iframe><iframe src="//vk.com/video-1_8">`,
			"https://vkvideo.ru/video-1_8",
		},
		{
			"имя сервиса в пути запасной ссылки",
			`<a href="https://example.org/cache/ok.ru/video/999"><a href="//example.org/a=ok.ru/video/999">`,
			"",
		},
		{
			"экранированный адрес плеера в одинарных кавычках",
			`{'embedUrl':'https:\/\/www.youtube.com\/embed\/abcdefghijk'}`,
			"https://www.youtube.com/watch?v=abcdefghijk",
		},
		{
			"экранирование JSON в запасной ссылке",
			`{"videoUrl":"https:\/\/vk.com\/video-1_8"}<a href="https://ok.ru/video/1234">`,
			"https://vkvideo.ru/video-1_8",
		},
		{
			"экранированный лишний символ в ID YouTube",
			`{"embedUrl":"https://youtube.com/embed/abcdefghijk\u006c"}`,
			"",
		},
	}
	for _, c := range cases {
		if got := findSourceURL(c.body); got != c.want {
			t.Errorf("%s: findSourceURL() = %q, want %q", c.name, got, c.want)
		}
	}
}

type telegramStub func(*http.Request) string

func (fn telegramStub) Do(req *http.Request) (*http.Response, error) {
	body := fn(req)
	if body == "" {
		body = `{"ok":true,"result":{"message_id":12}}`
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func testBot(t *testing.T, fn telegramStub) *bot.Bot {
	t.Helper()
	b, err := bot.New("1:test", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, fn))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPrivateAdmin(t *testing.T) {
	oldAdmin, oldLog := adminChatID, logPath
	t.Cleanup(func() { adminChatID, logPath = oldAdmin, oldLog })
	adminChatID = 11
	logPath = filepath.Join(t.TempDir(), "bot.log")
	if err := os.WriteFile(logPath, []byte("тест"), 0600); err != nil {
		t.Fatal(err)
	}
	var chats []string
	b := testBot(t, func(r *http.Request) string {
		chats = append(chats, r.FormValue("chat_id"))
		return ""
	})
	for _, tc := range []struct {
		uid, chat int64
		want      bool
	}{{11, -77, false}, {12, 12, false}, {11, 11, true}} {
		if privateAdmin(tc.uid, tc.chat) != tc.want {
			t.Fatalf("неверный доступ к сессии Instagram для %+v", tc)
		}
		logCmd(t.Context(), b, &models.Update{Message: &models.Message{From: &models.User{ID: tc.uid}, Chat: models.Chat{ID: tc.chat}}})
	}
	if strings.Join(chats, ",") != "11" {
		t.Fatalf("получатели журнала: %v", chats)
	}
}

func TestCheckDownloadURL(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "0.0.0.0", "10.1.1.1", "172.16.0.1", "192.168.0.1", "169.254.169.254", "100.64.0.1", "[::1]", "[::ffff:127.0.0.1]", "[fc00::1]", "user@8.8.8.8"} {
		if checkDownloadURL(t.Context(), "http://"+host+"/video") == nil {
			t.Errorf("принят внутренний адрес %s", host)
		}
	}
	if err := checkDownloadURL(t.Context(), "https://8.8.8.8/watch"); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupOrphans(t *testing.T) {
	useTempDownloadDir(t)
	stale := filepath.Join(downloadDir, "tg-video-123")
	active := filepath.Join(downloadDir, "tg-video-456")
	foreign := filepath.Join(downloadDir, "other")
	similar := filepath.Join(downloadDir, "tg-video-notes")
	file := filepath.Join(downloadDir, "tg-video-notes.txt")
	for _, dir := range []string{stale, active, foreign, similar} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("тест"), 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	for _, path := range []string{stale, foreign, similar, file} {
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanupOrphanTempDirs(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("устаревший каталог остался")
	}
	for _, path := range []string{active, foreign, similar, file} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSaveSettingsAtomic(t *testing.T) {
	oldPath, old := settingsPath, settings
	t.Cleanup(func() { settingsPath, settings = oldPath, old })
	settingsPath = filepath.Join(t.TempDir(), "settings.json")
	settings.StartupNotify = true
	if err := saveSettings(); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	settings.StartupNotify = false
	if err := saveSettings(); err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	settings.StartupNotify = true
	loadSettings()
	if os.SameFile(first, second) || settings.StartupNotify {
		t.Fatal("файл не заменён целиком")
	}
}

func TestRetryTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		n := 0
		err := retryOnTransient(t.Context(), 3, isTransientErr, func() error { n++; return errors.New("connection reset") })
		if err == nil || n != 3 || time.Since(start) != 3*time.Second {
			t.Fatalf("попыток %d, прошло %v, ошибка %v", n, time.Since(start), err)
		}
		start = time.Now()
		n = 0
		err = retryOnTransient(t.Context(), 2, retryUpload, func() error {
			n++
			if n == 1 {
				return &bot.TooManyRequestsError{RetryAfter: 7}
			}
			return nil
		})
		if err != nil || n != 2 || time.Since(start) != 7*time.Second {
			t.Fatalf("не выдержана пауза Telegram: %v", err)
		}
	})
}

func useTempDownloadDir(t *testing.T) {
	t.Helper()
	old := downloadDir
	t.Cleanup(func() { downloadDir = old })
	downloadDir = t.TempDir()
}

func stubDownloader(t *testing.T, script string) {
	t.Helper()
	useTempDownloadDir(t)
	bin := filepath.Join(t.TempDir(), "yt-dlp")
	data := `#!/bin/sh
set -eu
case " $* " in *" --no-playlist --playlist-items 1 --no-write-playlist-metafiles "*) ;; *) exit 5;; esac
args="$*"
while [ "$1" != "--print-to-file" ]; do shift; done
case "$2" in after_move:*) ;; *) exit 6;; esac
cd "$(dirname "$3")"
` + script
	if err := os.WriteFile(bin, []byte(data), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YT_DLP_BIN", bin)
	probe := filepath.Join(filepath.Dir(bin), "ffprobe")
	if err := os.WriteFile(probe, []byte(`#!/bin/sh
echo '{"streams":[{"codec_type":"video","nb_read_packets":"1"}]}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const completeDownload = `
echo video > Film.final2.mp4
printf '{"filepath":"%s/Film.final2.mp4","duration":10,"width":480,"height":360}' "$PWD" > result.json
echo '{"duration":70}' > Z.info.json
echo audio > A.f140.m4a
`

func TestDownloadLadder(t *testing.T) {
	stubDownloader(t, `
case "$args" in
  *res:720*) dd if=/dev/zero of=large.mp4 bs=1 count=1 seek=52428800 2>/dev/null
    printf '137\n136\n' > format.txt
    printf '{"filepath":"%s/large.mp4"}' "$PWD" > result.json
    exit 0;;
  *res:480*) ;;
  *) exit 7;;
esac
`+completeDownload)
	r, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(r.filePath) != "Film.final2.mp4" || r.duration != 10*time.Second || r.width != 480 || r.height != 360 {
		t.Fatalf("неверный результат: %+v", r)
	}
}

func TestForbiddenAudioFragment(t *testing.T) {
	stubDownloader(t, `
case "$args" in
 *'-f bv[vcodec'*res:720*)
    printf '137\n136\n140\n' > format.txt
    echo video > film.f137.mp4
    echo 'ERROR: [download] Got error: HTTP Error 403: Forbidden. Giving up after 10 retries'
    exit 1;;
 *'-f bv[format_id!="140"][vcodec'*res:720*) ;;
 *) exit 1;;
esac
`+completeDownload)
	if _, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestIncompleteVideo(t *testing.T) {
	stubDownloader(t, `
echo audio > track.f140.m4a
touch video.mp4.part
printf '{"filepath":"%s/track.f140.m4a"}' "$PWD" > result.json
`)
	r, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
	if r != nil || !errors.Is(err, errVideoTooLarge) {
		t.Fatalf("результат: %+v, ошибка: %v", r, err)
	}
	if dirs, err := os.ReadDir(downloadDir); err != nil || len(dirs) > 0 {
		t.Fatalf("не очищены временные файлы: %v %v", dirs, err)
	}
}

func TestDownloadAndSend(t *testing.T) {
	stubDownloader(t, "echo 'PROG:5%|1|20|2'\n"+completeDownload)
	oldAttempts, oldErrors := statsAttempts, statsErrors
	t.Cleanup(func() { statsAttempts, statsErrors = oldAttempts, oldErrors })
	for _, tc := range []struct {
		name, reply, want string
		failed            int64
	}{
		{"успех", "", "sendVideo", 0},
		{"формат", `{"ok":false,"error_code":400,"description":"Bad Request: VIDEO_CONTENT_TYPE_INVALID"}`, "sendVideo,sendDocument", 0},
		{"документ без подтверждения", `{"ok":false,"error_code":400,"description":"invalid video"}`, "sendVideo,sendDocument", 1},
		{"чат", `{"ok":false,"error_code":400,"description":"chat not found"}`, "sendVideo", 1},
		{"запрещено", `{"ok":false,"error_code":403,"description":"Forbidden"}`, "sendVideo", 1},
		{"авторизация", `{"ok":false,"error_code":401,"description":"Unauthorized"}`, "sendVideo", 1},
		{"лимит", `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`, "sendVideo", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statsAttempts, statsErrors = 0, 0
			var files []string
			var progress bool
			b := testBot(t, func(r *http.Request) string {
				method := filepath.Base(r.URL.Path)
				switch method {
				case "sendVideo", "sendDocument":
					files = append(files, method)
					if method == "sendVideo" {
						return tc.reply
					}
					if tc.failed != 0 {
						return `{"ok":true,"result":null}`
					}
				case "editMessageText":
					deadline, ok := r.Context().Deadline()
					if !ok || time.Until(deadline) > 2*time.Second {
						t.Error("нет таймаута обновления статуса")
					}
					if strings.Contains(r.FormValue("text"), "5%") {
						progress = true
					}
				case "deleteMessage":
					return `{"ok":true,"result":true}`
				}
				return ""
			})
			defaultHandler(t.Context(), b, &models.Update{Message: &models.Message{Text: "https://8.8.8.8/video", From: &models.User{ID: 11}, Chat: models.Chat{ID: 11}}})
			if !progress || strings.Join(files, ",") != tc.want || statsAttempts != 1 || statsErrors != tc.failed {
				t.Fatalf("прогресс %v, вызовы %v, попыток %d, ошибок %d", progress, files, statsAttempts, statsErrors)
			}
			if len(downloadSem) != 0 || len(sendSem) != 0 || len(perChatActive) != 0 {
				t.Fatal("заняты слоты")
			}
		})
	}
}

func TestDownloadResultRejectsInvalidPaths(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "other.mp4")
	if err := os.WriteFile(outside, []byte("тест"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.mp4")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "result.json")
	for _, path := range []string{outside, link, manifest, filepath.Join(dir, "missing.mp4")} {
		if err := os.WriteFile(manifest, []byte(fmt.Sprintf(`{"filepath":%q}`, path)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readDownloadResult(dir); err == nil {
			t.Errorf("принят путь %s", path)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestYandexErrorPage(t *testing.T) {
	old := sourceClient
	defer func() { sourceClient = old }()
	requested := false
	sourceClient = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		requested = true
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`<a href="https://vk.com/video-1_2">Ещё</a>`))}, nil
	})}
	const url = "https://YANDEX.RU/video/preview/123"
	got := resolveVideoSource(t.Context(), url)
	if !requested || got != url {
		t.Errorf("404: получено %s", got)
	}
}

func TestChatSlots(t *testing.T) {
	var wg sync.WaitGroup
	winners := make(chan bool, 100)
	for range 100 {
		wg.Go(func() {
			if acquired, _ := acquireChatSlot(11); acquired {
				winners <- true
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("одновременно допущено %d", len(winners))
	}
	releaseChatSlot(11)
	if acquired, _ := acquireChatSlot(11); !acquired {
		t.Fatal("слот не освобождён")
	}
	releaseChatSlot(11)
}

func TestFloodOnProgress(t *testing.T) {
	stubDownloader(t, "echo 'PROG:5%|1|20|2'\n"+completeDownload)
	attempts, errs := statsAttempts, statsErrors
	t.Cleanup(func() { statsAttempts, statsErrors = attempts, errs })
	var calls []string
	b := testBot(t, func(r *http.Request) string {
		method := filepath.Base(r.URL.Path)
		calls = append(calls, method)
		if method == "editMessageText" {
			return `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`
		}
		return ""
	})
	handleVideoURL(t.Context(), b, 11, 11, "тест", "https://8.8.8.8/video")
	if strings.Join(calls, ",") != "sendMessage,editMessageText" {
		t.Fatalf("повторный запрос в период ограничения: %v", calls)
	}
	if entries, err := os.ReadDir(downloadDir); err != nil || len(entries) > 0 {
		t.Fatalf("не очищены файлы: %v %v", entries, err)
	}
}

func TestEnvReadFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := loadEnvFile(); err != nil {
		t.Fatalf("отсутствие .env допустимо: %v", err)
	}
	t.Setenv("ALLOWED_USER_IDS", "")
	for _, line := range []string{"ALLOWED_USER_IDS=" + strings.Repeat("123456789,", 6700), "ALLOWED_USER_IDS=11\x00",
		"ALLOWED_USER_IDS 11", "ALLOWED_USER_IDS='11", "ALLOWED_USER_IDS='11' лишнее", "bad name=42"} {
		if err := os.WriteFile(".env", []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		if err := loadEnvFile(); err == nil {
			t.Fatal("ошибка чтения белого списка проигнорирована")
		}
	}
	for _, line := range []string{"export ALLOWED_USER_IDS=42", "ALLOWED_USER_IDS: 42", "ALLOWED_USER_IDS=11\nALLOWED_USER_IDS='42'",
		`ALLOWED_USER_IDS="42" # владелец`, "ALLOWED_USER_IDS='42'\t# владелец", "ALLOWED_USER_IDS=42 # владелец"} {
		if err := os.Unsetenv("ALLOWED_USER_IDS"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(".env", []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		if err := loadEnvFile(); err != nil || os.Getenv("ALLOWED_USER_IDS") != "42" {
			t.Fatalf("не прочитан список %q: %v", line, err)
		}
	}
	if err := os.WriteFile(".env", []byte("ALLOWED_USER_IDS=11"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnvFile(); err != nil || os.Getenv("ALLOWED_USER_IDS") != "42" {
		t.Fatalf("нарушен приоритет окружения: %v", err)
	}
	t.Setenv("ALLOWED_USER_IDS", "")
	if err := loadEnvFile(); err != nil || os.Getenv("ALLOWED_USER_IDS") != "" {
		t.Fatalf("перезаписано пустое значение из окружения: %v", err)
	}
}

func TestEnvHashInValue(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("TEST_HASH", "")
	for line, want := range map[string]string{
		`TEST_HASH="a #b" # текст`: "a #b",
		"TEST_HASH='a #b'":         "a #b",
		"TEST_HASH=a#b # текст":    "a#b",
	} {
		if err := os.Unsetenv("TEST_HASH"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(".env", []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		if err := loadEnvFile(); err != nil || os.Getenv("TEST_HASH") != want {
			t.Fatalf("%q: %q, %v", line, os.Getenv("TEST_HASH"), err)
		}
	}
}

func TestHandlerLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		active := make(chan struct{}, 12)
		var client telegramStub = func(req *http.Request) string {
			if req.FormValue("offset") == "13" {
				<-req.Context().Done()
				return `{"ok":true,"result":[]}`
			}
			var updates []string
			for i := 1; i <= 12; i++ {
				updates = append(updates, fmt.Sprintf(`{"update_id":%d,"message":{"text":"test"}}`, i))
			}
			return `{"ok":true,"result":[` + strings.Join(updates, ",") + `]}`
		}
		opts := append(botOptions("тест"), bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client), bot.WithDefaultHandler(func(context.Context, *bot.Bot, *models.Update) {
			active <- struct{}{}
			<-ctx.Done()
		}))
		b, err := bot.New("1:test", opts...)
		if err != nil {
			t.Fatal(err)
		}
		go b.Start(ctx)
		synctest.Wait()
		if len(active) != 10 {
			t.Fatalf("одновременно запущено обработчиков: %d", len(active))
		}
	})
}

func deliverOwnerNotice(t *testing.T, b *bot.Bot) {
	t.Helper()
	select {
	case text := <-ownerNotices:
		if err := sendTextWithRetry(t.Context(), b, adminChatID, text); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("нет уведомления владельцу")
	}
}

func TestOwnerQueue(t *testing.T) {
	admin := adminChatID
	adminChatID = 42
	defer func() { adminChatID = admin }()
	synctest.Test(t, func(t *testing.T) {
		previous := ownerNotices
		ownerNotices = make(chan string, 2)
		defer func() { ownerNotices = previous }()
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); synctest.Wait() }()
		start := time.Now()
		var calls []string
		b := testBot(t, func(r *http.Request) string {
			calls = append(calls, time.Since(start).String()+"/"+r.FormValue("text"))
			if len(calls) == 1 {
				return `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`
			}
			return ""
		})
		pauseChatFor(42, 30*time.Second)
		notifyOwner(42, "свой запрос")
		notifyOwner(11, "один")
		notifyOwner(12, "два")
		notifyOwner(13, "сверх лимита")
		go sendOwnerNotices(ctx, b, nil)
		synctest.Wait()
		if time.Since(start) != 0 {
			t.Fatal("обработчик ждал завершения паузы")
		}
		time.Sleep(121 * time.Second)
		synctest.Wait()
		if strings.Join(calls, ",") != "30s/один,2m0s/один,2m0s/два" {
			t.Fatal(calls)
		}
	})
}

func TestForbiddenBeforeDownload(t *testing.T) {
	admin := adminChatID
	adminChatID = 42
	t.Cleanup(func() { adminChatID = admin })
	attempts, errs := statsAttempts, statsErrors
	t.Cleanup(func() { statsAttempts, statsErrors = attempts, errs })
	stubDownloader(t, `touch ../started`+completeDownload)
	for _, response := range []string{
		`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`,
		`{"ok":false,"error_code":400,"parameters":{"migrate_to_chat_id":-123}}`,
		`{"ok":false,"error_code":401}`,
		`{"ok":false,"error_code":403}`,
		`{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`,
	} {
		calls := 0
		var notice string
		b := testBot(t, func(r *http.Request) string {
			if r.FormValue("chat_id") == "42" {
				notice = r.FormValue("text")
				return ""
			}
			calls++
			return response
		})
		handleVideoURL(t.Context(), b, 11, 11, "тест", "https://8.8.8.8/video")
		deliverOwnerNotice(t, b)
		if !strings.Contains(notice, "https://8.8.8.8/video") || !strings.Contains(notice, "Telegram") {
			t.Fatalf("%s: нет уведомления владельцу: %q", response, notice)
		}
		_, err := os.Stat(filepath.Join(downloadDir, "started"))
		if calls != 1 || !os.IsNotExist(err) || len(downloadSem) != 0 || len(perChatActive) != 0 {
			t.Fatalf("%s: вызовов %d, загрузчик %v", response, calls, err)
		}
	}
}

func TestSlowOwnerNotification(t *testing.T) {
	stubDownloader(t, completeDownload)
	admin, attempts, errs := adminChatID, statsAttempts, statsErrors
	t.Cleanup(func() { adminChatID, statsAttempts, statsErrors = admin, attempts, errs })
	adminChatID = 42
	var calls []string
	b := testBot(t, func(r *http.Request) string {
		method := filepath.Base(r.URL.Path)
		maxWait := 10 * time.Second
		switch {
		case method == "sendMessage" && r.FormValue("chat_id") == "11":
			if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > maxWait {
				t.Error("нет короткого таймаута у первого статуса")
			}
			return ""
		case method == "deleteMessage":
			maxWait = 5 * time.Second
		case method == "sendMessage" && r.FormValue("chat_id") == "42":
		default:
			return ""
		}
		calls = append(calls, method)
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > maxWait || len(downloadSem) != 0 || len(perChatActive) != 0 {
			t.Errorf("%s: нет таймаута или не освобождены слоты", method)
		}
		if entries, err := os.ReadDir(downloadDir); err != nil || len(entries) != 0 {
			t.Errorf("%s: остались файлы %v %v", method, entries, err)
		}
		if method == "deleteMessage" {
			return `{"ok":true,"result":true}`
		}
		return ""
	})
	handleVideoURL(t.Context(), b, 11, 11, "тест", "https://8.8.8.8/video")
	deliverOwnerNotice(t, b)
	if strings.Join(calls, ",") != "deleteMessage,sendMessage" {
		t.Fatal(calls)
	}
}

func TestOwnerNotifiedAfterUserFlood(t *testing.T) {
	stubDownloader(t, "echo 'ERROR: private video' >&2; exit 1")
	admin, attempts, errs := adminChatID, statsAttempts, statsErrors
	t.Cleanup(func() { adminChatID, statsAttempts, statsErrors = admin, attempts, errs })
	adminChatID = 42
	var calls []string
	b := testBot(t, func(r *http.Request) string {
		chat := r.FormValue("chat_id")
		calls = append(calls, filepath.Base(r.URL.Path)+"/"+chat)
		if chat == "11" && len(calls) == 2 {
			if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 10*time.Second {
				t.Error("нет короткого таймаута у сообщения об ошибке")
			}
			return `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`
		}
		if chat == "42" && !strings.Contains(r.FormValue("text"), "private video") {
			t.Error("владелец не получил причину ошибки")
		}
		return ""
	})
	handleVideoURL(t.Context(), b, 11, 11, "Иван", "https://8.8.8.8/video")
	deliverOwnerNotice(t, b)
	if strings.Join(calls, ",") != "sendMessage/11,sendMessage/11,sendMessage/42" {
		t.Fatalf("вызовы Telegram: %v", calls)
	}
}

func TestDeleteStatusAfterFlood(t *testing.T) {
	const chatID = 82
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := make(chan time.Duration, 3)
		b := testBot(t, func(r *http.Request) string {
			calls <- time.Since(start)
			return `{"ok":false,"error_code":429,"parameters":{"retry_after":7}}`
		})
		deleteStatus(t.Context(), b, chatID, 12)
		if len(calls) != 1 || time.Since(start) != 0 {
			t.Fatal("обработчик ждал или не выдержал паузу")
		}
		// Пока удаление ждёт повторной попытки, пришло более долгое ограничение.
		time.Sleep(time.Second)
		if ok, paused := acquireChatSlot(chatID); ok || !paused {
			releaseChatSlot(chatID)
			t.Fatal("принята ссылка во время паузы удаления")
		}
		setChatPause(chatID, start.Add(10*time.Second))
		defer setChatPause(chatID, time.Time{})
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(calls) != 2 || <-calls != 0 || <-calls != 10*time.Second {
			t.Fatal("не соблюдена пауза перед удалением статуса")
		}
		setChatPause(chatID, time.Time{})
		if time.Until(chatPauseUntil(chatID)) != 6*time.Second {
			t.Fatal("потеряна пауза после повторного удаления")
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if len(calls) != 0 || !chatPauseUntil(chatID).IsZero() {
			t.Fatal("лишнее удаление или не снята пауза")
		}
	})
}

func TestTextRetryAfterExtendedPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chatID = 84
		start := time.Now()
		calls := 0
		b := testBot(t, func(r *http.Request) string {
			calls++
			if calls == 1 {
				time.AfterFunc(time.Second, func() { pauseChatFor(chatID, 5*time.Second) })
				return `{"ok":false,"error_code":429,"parameters":{"retry_after":3}}`
			}
			return ""
		})
		err := sendTextWithRetry(t.Context(), b, chatID, "тест")
		if err != nil || calls != 2 || time.Since(start) != 6*time.Second {
			t.Fatalf("попыток %d, прошло %v, ошибка %v", calls, time.Since(start), err)
		}
		synctest.Wait()
	})
}

func TestTextDeadlineRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeoutAt int
		want      string
	}{
		{"уведомление владельца", 1, "sendMessage,sendMessage"},
		{"ошибка скачивания", 2, "sendMessage,sendMessage,editMessageText"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, errs := statsAttempts, statsErrors
			defer func() { statsAttempts, statsErrors = attempts, errs }()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var calls []string
				client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
					method := filepath.Base(req.URL.Path)
					calls = append(calls, method)
					if len(calls) == tc.timeoutAt {
						if _, ok := req.Context().Deadline(); !ok {
							t.Fatal("у отправки нет таймаута")
						}
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return telegramStub(func(*http.Request) string { return "" }).Do(req)
				})}
				b, err := bot.New("1:test", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
				if err != nil {
					t.Fatal(err)
				}
				if tc.timeoutAt == 1 {
					if err := sendTextWithRetry(t.Context(), b, 86, "тест"); err != nil {
						t.Fatal(err)
					}
				} else {
					handleVideoURL(t.Context(), b, 86, 86, "тест", "http://127.0.0.1/test")
					if len(downloadSem) != 0 {
						t.Fatal("слот занят во время повтора")
					}
					time.Sleep(time.Second)
					synctest.Wait()
				}
				if strings.Join(calls, ",") != tc.want || time.Since(start) != 11*time.Second {
					t.Fatalf("вызовы %v за %v", calls, time.Since(start))
				}
			})
		})
	}
}

func TestCommandFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chat = 85
		calls := 0
		b := testBot(t, func(r *http.Request) string {
			calls++
			if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 10*time.Second {
				t.Error("нет короткого таймаута ответа на команду")
			}
			return `{"ok":false,"error_code":429,"parameters":{"retry_after":30}}`
		})
		update := &models.Update{Message: &models.Message{Chat: models.Chat{ID: chat}}}
		helpCmd(t.Context(), b, update)
		startCmd(t.Context(), b, update)
		if got, paused := acquireChatSlot(chat); got || !paused || calls != 1 {
			releaseChatSlot(chat)
			t.Fatalf("пауза %v, вызовов %d", paused, calls)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if got, _ := acquireChatSlot(chat); !got {
			t.Fatal("чат остался заблокирован")
		}
		releaseChatSlot(chat)
	})
}

func TestFailureNoticeDuringFlood(t *testing.T) {
	stubDownloader(t, "echo 'ERROR: private video' >&2; exit 1")
	attempts, errs := statsAttempts, statsErrors
	t.Cleanup(func() { statsAttempts, statsErrors = attempts, errs })
	synctest.Test(t, func(t *testing.T) {
		const chatID = 83
		start := time.Now()
		var notices []time.Duration
		started := make(chan struct{})
		b := testBot(t, func(r *http.Request) string {
			if filepath.Base(r.URL.Path) == "deleteMessage" {
				if time.Since(start) != 0 {
					return `{"ok":true,"result":true}`
				}
				close(started)
				time.Sleep(time.Second)
				return `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`
			}
			if strings.Contains(r.FormValue("text"), "private video") {
				notices = append(notices, time.Since(start))
				if len(notices) == 1 {
					return `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`
				}
			}
			return ""
		})
		// Удаление прежнего статуса началось до первого ограничения.
		go deleteStatus(t.Context(), b, chatID, 10)
		<-started
		handleVideoURL(t.Context(), b, chatID, chatID, "тест", "https://8.8.8.8/video")
		if time.Since(start) != 0 || len(downloadSem) != 0 {
			t.Error("обработчик ждал повторного уведомления")
		}
		if ok, paused := acquireChatSlot(chatID); ok || !paused {
			releaseChatSlot(chatID)
			t.Error("чат не защищён на время повтора уведомления")
		}
		time.Sleep(92 * time.Second)
		synctest.Wait()
		if len(notices) != 2 || notices[0] != 0 || notices[1] != 91*time.Second {
			t.Fatalf("время уведомлений: %v", notices)
		}
	})
}

func TestOverlappingChatPauses(t *testing.T) {
	for _, tc := range []struct{ method, videoReply string }{
		{"editMessageText", `{"ok":false,"error_code":429,"parameters":{"retry_after":61}}`},
		{"deleteMessage", ""},
	} {
		t.Run(tc.method, func(t *testing.T) {
			stubDownloader(t, completeDownload)
			attempts, errs := statsAttempts, statsErrors
			t.Cleanup(func() { statsAttempts, statsErrors = attempts, errs })
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var calls []time.Duration
				var b *bot.Bot
				b = testBot(t, func(r *http.Request) string {
					method := filepath.Base(r.URL.Path)
					switch method {
					case "sendMessage":
						if r.FormValue("text") == "занято" {
							return `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`
						}
					case "sendVideo":
						sendBusy(t.Context(), b, 81, "занято")
						return tc.videoReply
					case "editMessageText", "deleteMessage":
						if method == "deleteMessage" || strings.Contains(r.FormValue("text"), "Telegram ограничил") {
							if method != tc.method {
								t.Errorf("ожидался %s, вызван %s", tc.method, method)
							}
							calls = append(calls, time.Since(start))
						}
					}
					return ""
				})
				handleVideoURL(t.Context(), b, 81, 81, "тест", "https://8.8.8.8/video")
				if time.Since(start) != 0 || len(downloadSem) != 0 || len(sendSem) != 0 {
					t.Fatal("обработчик или слот занят до конца паузы")
				}
				time.Sleep(91 * time.Second)
				synctest.Wait()
				if len(calls) != 1 || calls[0] != 90*time.Second {
					t.Fatalf("ожидался один вызов через 90 с, получено %v", calls)
				}
			})
		})
	}
}

func TestLongNotification(t *testing.T) {
	link := "https://example.com/" + strings.Repeat("я", 4050)
	reason := strings.Repeat("🙃", 4500)
	shorter := "https://example.com/" + strings.Repeat("я", 3900)
	if !strings.Contains(downloadFailNotifyText("Иван", shorter, "ошибка"), shorter) {
		t.Fatal("ссылка обрезана без необходимости")
	}
	for _, msg := range []string{downloadNotifyText("Иван", link, "файл.mp4", 2048, time.Second), downloadFailNotifyText("Иван", link, reason)} {
		if !utf8.ValidString(msg) || utf8.RuneCountInString(msg) > maxMessageLen || (!strings.Contains(msg, "файл.mp4") && !strings.Contains(msg, "🙃")) {
			t.Fatal("потерян результат или превышен лимит")
		}
	}
	var text string
	b := testBot(t, func(r *http.Request) string { text = r.FormValue("text"); return "" })
	sendTextWithRetry(t.Context(), b, 11, reason)
	if utf8.RuneCountInString(text) != maxMessageLen || !strings.HasSuffix(text, "…") {
		t.Fatal("неверная длина ошибки")
	}
}

func TestMaxFilesizeInTitle(t *testing.T) {
	stubDownloader(t, completeDownload+`
case "$args" in
 *"-f best["*res:240*) echo '[download] Destination: File is larger than max-filesize.mp4';;
 *) printf '137\n136\n' > format.txt; echo '[download] File is larger than max-filesize (x)'
    echo '{"filepath":"'"$PWD"'/A.f140.m4a"}' > result.json;;
esac
`)
	r, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
	if err != nil || r == nil || filepath.Base(r.filePath) != "Film.final2.mp4" {
		t.Fatalf("неверный выбор файла: %+v %v", r, err)
	}
}

func TestSplit240BeforeMuxed(t *testing.T) {
	stubDownloader(t, `
case "$args" in
 *"-f best["*) echo 'ERROR: готовый файл выбран раньше 240p' >&2; exit 1;;
 *"-f bv["*res:240*) ;;
 *) printf '137\n136\n' > format.txt; echo '[download] File is larger than max-filesize (x)'; exit 0;;
esac
`+completeDownload)
	if _, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, ""); err != nil {
		t.Fatalf("пропущены раздельные дорожки 240p: %v", err)
	}
}

func TestDownloadKillsChildren(t *testing.T) {
	stubDownloader(t, `
(sleep 0.5; echo survived > child) &
echo 'PROG:5%|1|20|2'
wait
`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := runYtDlpDownload(ctx, downloadDir, ytDlpArgs(downloadDir, "res:720", false, ""), func(_, _, _, _ string) { cancel() })
	if err == nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("загрузка не отменена: %v", err)
	}
	if _, err := os.Stat(filepath.Join(downloadDir, "child")); !os.IsNotExist(err) {
		t.Fatal("дочерний процесс пережил отмену")
	}
}

func TestDownloadKillsChildrenOnFailure(t *testing.T) {
	stubDownloader(t, `
(sleep 0.4; echo survived > child) >/dev/null 2>&1 &
exit 1
`)
	_, err := runYtDlpDownload(t.Context(), downloadDir, ytDlpArgs(downloadDir, "res:720", false, ""), nil)
	if err == nil {
		t.Fatal("проигнорирована ошибка загрузчика")
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(downloadDir, "child")); !os.IsNotExist(err) {
		t.Fatal("дочерний процесс пережил ошибку загрузчика")
	}
}

func TestDownloadSize(t *testing.T) {
	dir := t.TempDir()
	for i, size := range []int64{maxFileSize, maxFileSize, 21 << 20} {
		name := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, size); err != nil {
			t.Fatal(err)
		}
		err := checkDownloadSize(dir)
		if (i < 2 && err != nil) || (i == 2 && !errors.Is(err, errVideoTooLarge)) {
			t.Fatalf("файлов %d: %v", i+1, err)
		}
	}
}

func TestDownloadFailureReason(t *testing.T) {
	for _, tc := range []struct{ name, script, reason string }{
		{"первая непустая ошибка", `printf 'WARNING: тест\nERROR:   \n  ERROR: Private video. Sign in\nERROR: другая ошибка\n'; exit 1`, "Private video. Sign in"},
		{"длинный вывод", `head -c 270000 /dev/zero | tr '\000' x
echo
echo 'ERROR: Private video'
exit 1`, "Private video"},
		{"сбой после превышения размера", `case "$args" in
 *res:720*) printf '137\n136\n' > format.txt; echo '[download] File is larger than max-filesize'; exit 0;;
 *res:480*) echo 'ERROR: Postprocessing: ffmpeg failed';;
esac
exit 1`, "Postprocessing: ffmpeg failed"},
		{"форматы исчерпаны", `case "$args" in
 *res:720*) printf '137\n136\n' > format.txt; echo '[download] File is larger than max-filesize'; exit 0;;
esac
echo 'ERROR: Requested format is not available'; exit 1`, errVideoTooLarge.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubDownloader(t, tc.script)
			_, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
			if err == nil || err.Error() != tc.reason {
				t.Fatalf("ожидалось %q, получено %v", tc.reason, err)
			}
		})
	}
}

func TestExcludeOversizedFormat(t *testing.T) {
	stubDownloader(t, `
case "$args" in
 *res:720*) printf '137\n140\n' > format.txt; echo '[download] File is larger than max-filesize'; exit 0;;
 *'bv[format_id!="137"]'*res:480*) ;;
 *) exit 1;;
esac
`+completeDownload)
	if _, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestOversizedVideoDuringAudioDownload(t *testing.T) {
	stubDownloader(t, `
case "$args" in
 *res:720*)
    printf '137\n136\n140\n' > format.txt
    dd if=/dev/zero of=film.f137.mp4 bs=1 count=1 seek=52428800 2>/dev/null
    touch film.f140.m4a.part
    exit 0;;
 *'bv[format_id!="137"]'*res:480*) ;;
 *) echo 'ERROR: Requested format is not available'; exit 1;;
esac
`+completeDownload)
	if _, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestOversizedCompletedAudio(t *testing.T) {
	stubDownloader(t, `
case "$args" in
 *'-f bv[vcodec'*res:720*)
    printf '137\n136\n140\n' > format.txt
    echo video > film.f137.mp4
    dd if=/dev/zero of=film.f140.m4a bs=1 count=1 seek=52428800 2>/dev/null
    # Обе дорожки уже скачаны, проверка размера срабатывает во время склейки.
    sleep 2
    exit 1;;
 *'-f bv[format_id!="140"][vcodec'*res:720*) ;;
 *) echo 'ERROR: Requested format is not available'; exit 1;;
esac
`+completeDownload)
	if _, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestOversizedMerge(t *testing.T) {
	for _, otherAudio := range []string{"ok", "missing", "403", "metadata"} {
		t.Run(otherAudio, func(t *testing.T) {
			t.Setenv("OTHER_AUDIO", otherAudio)
			stubDownloader(t, `
case "$args" in
 *'ba[format_id!="140"]'*res:720*)
    echo retry >> ../tries
    case "$OTHER_AUDIO" in
      missing) echo 'ERROR: Requested format is not available'; exit 1;;
      metadata) echo 'ERROR: Unable to extract video information'; exit 1;;
      403)
        printf '137\n136\n139\n' > format.txt
        echo video > film.f137.mp4
        echo 'ERROR: unable to download video data: HTTP Error 403: Forbidden'; exit 1;;
    esac;;
 *res:720*)
    printf '137\n136\n140\n' > format.txt
    echo video > film.f137.mp4
    echo audio > film.f140.m4a
    dd if=/dev/zero of=film.mp4 bs=1 count=1 seek=52428800 2>/dev/null
    printf '{"filepath":"%s/film.mp4"}' "$PWD" > result.json
    exit 0;;
 *'format_id!="140"'*) exit 1;;
 *'bv[format_id!="137"]'*res:480*) [ "$OTHER_AUDIO" != ok ];;
 *) exit 1;;
esac
`+completeDownload)
			_, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
			tries, readErr := os.ReadFile(filepath.Join(downloadDir, "tries"))
			if otherAudio == "metadata" {
				if err == nil || !strings.Contains(err.Error(), "extract video information") {
					t.Fatalf("пропущена ошибка источника: %v", err)
				}
				return
			}
			if err != nil || readErr != nil || string(tries) != "retry\n" {
				t.Fatalf("ошибка %v, повторы %q, чтение %v", err, tries, readErr)
			}
		})
	}
}

func TestUnsupportedAudioIDKeepsVideo(t *testing.T) {
	stubDownloader(t, `
case "$args" in
 *res:720*)
    printf '137\n136\naudio!high\n' > format.txt
    echo video > film.f137.mp4
    echo '[download] File is larger than max-filesize'
    exit 0;;
 *'format_id!='*) echo 'ERROR: исключён неверный формат'; exit 1;;
esac
`+completeDownload)
	if _, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestBusyPauseWhileQueued(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(path, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{60, 61} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := sendSem
				sendSem = make(chan struct{}, 1)
				defer func() { sendSem = old }()
				sendSem <- struct{}{}
				start := time.Now()
				var sent bool
				b := testBot(t, func(r *http.Request) string {
					if filepath.Base(r.URL.Path) == "sendMessage" {
						return fmt.Sprintf(`{"ok":false,"error_code":429,"parameters":{"retry_after":%d}}`, seconds)
					}
					sent = true
					if time.Since(start) < time.Duration(seconds)*time.Second {
						t.Error("файл отправлен во время паузы")
					}
					return ""
				})
				done := make(chan error, 1)
				go func() { done <- sendVideoFile(t.Context(), b, 81, "", &downloadResult{filePath: path}) }()
				synctest.Wait()
				sendBusy(t.Context(), b, 81, "занято")
				<-sendSem
				synctest.Wait()
				if len(sendSem) != 0 {
					t.Error("слот занят во время паузы")
				}
				err := <-done
				if seconds == 60 {
					if !sent || err != nil || time.Since(start) != time.Minute {
						t.Errorf("отправка %v, ошибка %v, прошло %v", sent, err, time.Since(start))
					}
				} else if sent || floodDelay(err) != 61*time.Second || time.Since(start) != 0 {
					t.Errorf("длинная пауза: отправка %v, ошибка %v, прошло %v", sent, err, time.Since(start))
				}
				time.Sleep(time.Until(start.Add(time.Duration(seconds) * time.Second)))
				synctest.Wait()
			})
		})
	}
}

func TestSendSlotDuringRetry(t *testing.T) {
	t.Cleanup(func() { setChatPause(11, time.Time{}) })
	path := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(path, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var calls []string
		b := testBot(t, func(r *http.Request) string {
			if len(sendSem) != 1 {
				t.Error("отправка без ограничения памяти")
			}
			calls = append(calls, r.FormValue("chat_id"))
			if len(calls) == 1 {
				return `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`
			}
			return ""
		})
		send := func(chat int64) {
			if err := sendVideoFile(t.Context(), b, chat, "", &downloadResult{filePath: path}); err != nil {
				t.Error(err)
			}
		}
		go send(11)
		synctest.Wait()
		if len(sendSem) != 0 {
			t.Fatal("слот занят во время паузы")
		}
		if _, paused := acquireChatSlot(11); !paused {
			t.Fatal("чат не защищён от повторных запросов")
		}
		send(22)
		time.Sleep(time.Minute)
		synctest.Wait()
		if strings.Join(calls, ",") != "11,22,11" {
			t.Fatal(calls)
		}
	})
}

func TestLongFloodNotification(t *testing.T) {
	admin, attempts, errs := adminChatID, statsAttempts, statsErrors
	t.Cleanup(func() { adminChatID, statsAttempts, statsErrors = admin, attempts, errs })
	adminChatID = 42
	for _, method := range []string{"sendMessage", "editMessageText", "sendVideo"} {
		t.Run(method, func(t *testing.T) {
			stubDownloader(t, completeDownload)
			synctest.Test(t, func(t *testing.T) {
				var owner, starts int
				user := make(chan struct{}, 2)
				start := time.Now()
				b := testBot(t, func(r *http.Request) string {
					chat := r.FormValue("chat_id")
					if chat == "42" {
						owner++
					} else if strings.Contains(r.FormValue("text"), "Telegram ограничил") {
						if time.Since(start) < 90*time.Second {
							t.Error("раннее уведомление")
						}
						user <- struct{}{}
					} else if filepath.Base(r.URL.Path) == method {
						starts++
						return `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`
					}
					return ""
				})
				for range 4 {
					handleVideoURL(t.Context(), b, 11, 11, "Иван", "https://8.8.8.8/video")
				}
				deliverOwnerNotice(t, b)
				if starts != 1 || owner != 1 || len(user) != 0 || len(downloadSem) != 0 {
					t.Fatalf("владелец %d, пользователь %d, слоты %d", owner, len(user), len(downloadSem))
				}
				time.Sleep(91 * time.Second)
				synctest.Wait()
				if len(user) != 1 {
					t.Fatalf("уведомлений пользователю: %d", len(user))
				}
				if acquired, _ := acquireChatSlot(11); !acquired {
					t.Fatal("чат остался заблокирован")
				}
				releaseChatSlot(11)
			})
		})
	}
}

func TestRepeatedFlood(t *testing.T) {
	for _, always := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			calls := make(chan time.Duration, 5)
			b := testBot(t, func(r *http.Request) string {
				calls <- time.Since(start)
				if always || len(calls) == 1 {
					return `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`
				}
				return ""
			})
			setChatPause(31, start.Add(61*time.Second))
			go notifyAfterFlood(t.Context(), b, 31, &models.Message{ID: 1}, "ошибка")
			time.Sleep(62 * time.Second)
			synctest.Wait()
			if _, paused := acquireChatSlot(31); !paused {
				t.Fatal("повторная пауза потеряна")
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			want := 2
			if always {
				want = 3
			}
			if len(calls) != want {
				t.Fatalf("отправок: %d", len(calls))
			}
			for i := range want {
				if got := <-calls; got != time.Duration(61+2*i)*time.Second {
					t.Fatal(got)
				}
			}
			if acquired, _ := acquireChatSlot(31); !acquired {
				t.Fatal("чат не освобождён")
			}
			releaseChatSlot(31)
		})
	}
}

func TestDelayedNoticeTransientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := make(chan time.Duration, 3)
		b := testBot(t, func(*http.Request) string {
			calls <- time.Since(start)
			if len(calls) == 1 {
				return `{"ok":false,"error_code":500,"description":"connection reset"}`
			}
			return ""
		})
		setChatPause(31, start.Add(5*time.Second))
		notifyAfterFlood(t.Context(), b, 31, nil, "ошибка")
		if len(calls) != 2 || <-calls != 5*time.Second || <-calls != 6*time.Second {
			t.Fatal("не выдержана пауза перед повторной отправкой")
		}
	})
}

func TestAdminID(t *testing.T) {
	for s, want := range map[string]int64{"": 0, "0": 0, "-77": 0, "группа": 0, "42": 42, "9223372036854775808": 0} {
		if got := parseAdminID(s); got != want {
			t.Errorf("%q: получено %d, ожидалось %d", s, got, want)
		}
	}
}

func TestProbeVideo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	result := &downloadResult{filePath: "test.mp4"}
	if err := probeVideo(t.Context(), result); err != nil {
		t.Fatalf("без ffprobe: %v", err)
	}
	for _, tc := range []struct {
		streams string
		valid   bool
	}{
		{`[]`, false},
		{`[{"codec_type":"video"}]`, false},
		{`[{"codec_type":"video","nb_read_packets":"0"}]`, false},
		{`[{"codec_type":"video","nb_read_packets":"1"}]`, true},
	} {
		script := fmt.Sprintf("#!/bin/sh\necho '{\"streams\":%s,\"format\":{\"duration\":\"2.5\"}}'\n", tc.streams)
		if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		err := probeVideo(t.Context(), result)
		if (err == nil) != tc.valid || tc.valid && result.duration != 2500*time.Millisecond {
			t.Fatalf("дорожки %s, длительность %s, ошибка %v", tc.streams, result.duration, err)
		}
	}
}

func TestProbeStillAVIF(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
case "$*" in *format_tags=major_brand*) ;; *) exit 1;; esac
echo '{"streams":[{"codec_type":"video","nb_read_packets":"1","nb_frames":"1"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","tags":{"major_brand":"avif"}}}'
`
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := probeVideo(t.Context(), &downloadResult{filePath: "cover.mp4"}); !errors.Is(err, errInvalidVideo) {
		t.Fatalf("одиночный AVIF: %v", err)
	}
}

func TestProbeEditedMP4(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
case "$*" in
  *"-ignore_editlist true"*) packets=50; duration=2;;
  *) packets=25; duration=1;;
esac
printf '{"streams":[{"codec_type":"video","nb_frames":"50","nb_read_packets":"%s"}],"format":{"format_name":"mov,mp4","duration":"%s"}}' "$packets" "$duration"
`
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	result := &downloadResult{filePath: "edit.mp4"}
	if err := probeVideo(t.Context(), result); err != nil || result.duration != time.Second {
		t.Fatalf("видео с монтажом: %v, длительность %v", err, result.duration)
	}
}

func TestProbeFailureStopsLadder(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"готовый файл", completeDownload},
		{"ошибка склейки", `
printf '137\n136\n140\n' > format.txt
echo video > film.f137.mp4
echo audio > film.f140.m4a
echo 'ERROR: Postprocessing: Invalid data found when processing input' >&2
exit 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubDownloader(t, "echo try >> ../tries\n"+tc.script)
			probe := filepath.Join(filepath.Dir(ytDlpBin()), "ffprobe")
			if err := os.WriteFile(probe, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
			tries, readErr := os.ReadFile(filepath.Join(downloadDir, "tries"))
			if err == nil || !strings.Contains(err.Error(), "ffprobe") || readErr != nil || string(tries) != "try\n" {
				t.Fatalf("сбой проверки: %v, попытки: %q, %v", err, tries, readErr)
			}
		})
	}
}

func TestStartupNoticeTimeout(t *testing.T) {
	oldAdmin, oldStart, oldSettings := adminChatID, startTime, settings
	t.Cleanup(func() { adminChatID, startTime, settings = oldAdmin, oldStart, oldSettings })
	adminChatID, settings.StartupNotify = 42, true
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		b := testBot(t, func(r *http.Request) string {
			if filepath.Base(r.URL.Path) == "sendMessage" {
				<-r.Context().Done()
				return ""
			}
			cancel()
			return `{"ok":true,"result":[]}`
		})
		startBot(ctx, b, "тест")
		if startTime.Sub(start) != 5*time.Second || time.Since(start) != 5*time.Second {
			t.Fatal("готовность должна наступить после таймаута уведомления")
		}
	})
}

func TestBotShutdown(t *testing.T) {
	oldAdmin, oldStart, oldSettings := adminChatID, startTime, settings
	t.Cleanup(func() { adminChatID, startTime, settings = oldAdmin, oldStart, oldSettings })
	adminChatID, settings.StartupNotify = 42, false
	oldAttempts, oldErrors := statsAttempts, statsErrors
	t.Cleanup(func() { statsAttempts, statsErrors = oldAttempts, oldErrors })
	for _, tc := range []struct {
		name                     string
		delay, noticeDelay, want time.Duration
	}{
		{"успешная отправка", time.Second, time.Second, 2 * time.Second},
		{"зависшее уведомление", 29 * time.Second, time.Minute, 34 * time.Second},
		{"отмена зависшей отправки", time.Minute, 0, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubDownloader(t, "echo 'PROG:5%|1|20|2'\nsleep 0.1\n"+completeDownload)
			statsAttempts, statsErrors = 0, 0
			synctest.Test(t, func(t *testing.T) {
				previous := ownerNotices
				ownerNotices = make(chan string, cap(previous))
				defer func() { ownerNotices = previous }()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				notified := false
				var client telegramStub = func(r *http.Request) string {
					switch filepath.Base(r.URL.Path) {
					case "sendMessage":
						if r.FormValue("chat_id") == "42" {
							select {
							case <-time.After(tc.noticeDelay):
								notified = true
							case <-r.Context().Done():
							}
						}
					case "getUpdates":
						if r.FormValue("offset") == "1" {
							return `{"ok":true,"result":[{"update_id":1,"message":{"chat":{"id":11},"from":{"id":11},"text":"https://8.8.8.8/video"}}]}`
						}
						<-r.Context().Done()
						return `{"ok":true,"result":[]}`
					case "editMessageText":
						if strings.Contains(r.FormValue("text"), "5%") {
							cancel()
						}
					case "sendVideo":
						if ctx.Err() == nil {
							t.Error("остановка не началась во время скачивания")
							cancel()
						}
						select {
						case <-time.After(tc.delay):
						case <-r.Context().Done():
							return `{"ok":false,"error_code":400,"description":"canceled"}`
						}
					case "deleteMessage":
						return `{"ok":true,"result":true}`
					}
					return ""
				}
				opts := append(botOptions("тест"), bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
				b, err := bot.New("1:test", opts...)
				if err != nil {
					t.Fatal(err)
				}
				startBot(ctx, b, "тест")
				synctest.Wait()
				if time.Since(start) != tc.want || len(downloadSem) != 0 || len(sendSem) != 0 || len(perChatActive) != 0 {
					t.Fatalf("остановка за %s, остались слоты %d/%d/%d", time.Since(start), len(downloadSem), len(sendSem), len(perChatActive))
				}
				if notified != (tc.noticeDelay == time.Second) {
					t.Fatalf("уведомление доставлено: %v", notified)
				}
				if (statsAttempts == 1) != (tc.delay < 30*time.Second) || statsErrors != 0 {
					t.Fatalf("статистика после остановки: %d/%d", statsAttempts, statsErrors)
				}
			})
		})
	}
}

func TestExpiredProgressPause(t *testing.T) {
	const chat = 87
	if ok, _ := acquireChatSlot(chat); !ok {
		t.Fatal("чат уже занят")
	}
	defer setChatPause(chat, time.Time{})
	setChatPause(chat, time.Now().Add(-time.Second))
	calls := 0
	b := testBot(t, func(*http.Request) string { calls++; return "" })
	handleVideoURL(t.Context(), b, chat, chat, "тест", "https://example.invalid/")
	releaseChatSlot(chat)
	if calls != 1 {
		t.Fatal("истёкшая пауза скрыла предупреждение о занятости")
	}
	if ok, paused := acquireChatSlot(chat); ok || !paused {
		t.Fatal("во время отложенного уведомления принята новая ссылка")
	}
}

func TestBusyReplyPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if ok, _ := acquireChatSlot(81); !ok {
			t.Fatal("чат уже занят")
		}
		calls := 0
		b := testBot(t, func(req *http.Request) string {
			calls++
			if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 2*time.Second {
				t.Fatal("нет короткого таймаута предупреждения")
			}
			return `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`
		})
		for range 10 {
			handleVideoURL(t.Context(), b, 81, 81, "тест", "https://8.8.8.8/video")
		}
		releaseChatSlot(81)
		if _, paused := acquireChatSlot(81); !paused || calls != 1 || time.Since(start) != 0 {
			t.Fatalf("пауза %v, вызовов %d, прошло %v", paused, calls, time.Since(start))
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if ok, _ := acquireChatSlot(81); !ok {
			t.Fatal("чат остался заблокирован")
		}
		releaseChatSlot(81)
	})
}

func TestUploadRetry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(file, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		failure error
		body    io.Reader
		want    int
	}{
		{"отказ до отправки", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, nil, 2},
		{"потерянный ответ", io.ErrUnexpectedEOF, nil, 1},
		{"сброс при чтении", &net.OpError{Op: "read", Err: errors.New("connection reset")}, nil, 1},
		{"обрыв тела ответа", nil, iotest.ErrReader(io.ErrUnexpectedEOF), 1},
		{"оборванный JSON", nil, strings.NewReader(`{"ok":true,"result":`), 1},
		{"неверный тип результата", nil, strings.NewReader(`{"ok":true,"result":true}`), 1},
		{"пустой результат", nil, strings.NewReader(`{"ok":true,"result":null}`), 1},
		{"нет ID сообщения", nil, strings.NewReader(`{"ok":true,"result":{}}`), 1},
		{"нет ответа API", nil, strings.NewReader(`{}`), 1},
		{"неполная ошибка", nil, strings.NewReader(`{"description":"Gateway Timeout"}`), 1},
		{"таймаут шлюза", nil, strings.NewReader(`{"ok":false,"error_code":504,"description":"Gateway Timeout"}`), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
					calls++
					defer req.Body.Close()
					if tc.want == 1 {
						if _, err := io.Copy(io.Discard, req.Body); err != nil {
							t.Fatal(err)
						}
					}
					if calls == 1 {
						if tc.body != nil {
							return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(tc.body)}, nil
						}
						return nil, tc.failure
					}
					return telegramStub(func(*http.Request) string { return "" }).Do(req)
				})}
				b, err := bot.New("1:test", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
				if err != nil {
					t.Fatal(err)
				}
				err = sendVideoFile(t.Context(), b, 12, "", &downloadResult{filePath: file})
				if calls != tc.want || tc.want == 1 && !errors.Is(err, errDeliveryUnknown) || tc.want == 2 && err != nil {
					t.Fatalf("попыток %d, ошибка %v", calls, err)
				}
			})
		})
	}
}

func TestReadyAfterPoll(t *testing.T) {
	for _, first := range []string{`[]`, `[{"update_id":1}]`} {
		t.Run(first, func(t *testing.T) {
			checkReadyAfterPoll(t, first)
		})
	}
}

func checkReadyAfterPoll(t *testing.T, first string) {
	ready := 0
	var body string
	client := telegramClient{
		HttpClient: telegramStub(func(*http.Request) string { return body }),
		onReady:    func() { ready++ },
	}
	for _, tc := range []struct {
		method, response string
		want             int
	}{
		{"getMe", `{"ok":true,"result":{}}`, 0},
		{"getUpdates", `{"ok":false,"error_code":409}`, 0},
		{"getUpdates", `{"ok":true,"result":null}`, 0},
		{"getUpdates", `{"ok":true,"result":` + first + `}`, 1},
		{"getUpdates", `{"ok":true,"result":[]}`, 1},
	} {
		body = tc.response
		req, err := http.NewRequestWithContext(t.Context(), "POST", "https://example.invalid/"+tc.method, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(data) != body || ready != tc.want {
			t.Fatalf("%s: ответ %q, готовность %d, ошибка %v", tc.method, data, ready, err)
		}
	}
}

func TestDownloaderFailureStopsLadder(t *testing.T) {
	stubDownloader(t, "echo try >> ../tries\nexit 1")
	_, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
	tries, readErr := os.ReadFile(filepath.Join(downloadDir, "tries"))
	if err == nil || readErr != nil || string(tries) != "try\n" {
		t.Fatalf("ошибка %v, попытки %q, чтение %v", err, tries, readErr)
	}
}

func TestInformationErrorStopsLadder(t *testing.T) {
	stubDownloader(t, "echo try >> ../tries\necho 'ERROR: Unable to extract video information' >&2; exit 1")
	_, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
	tries, readErr := os.ReadFile(filepath.Join(downloadDir, "tries"))
	if err == nil || !strings.Contains(err.Error(), "information") || readErr != nil || string(tries) != "try\n" {
		t.Fatalf("ошибка %v, попытки %q, чтение %v", err, tries, readErr)
	}
}

func TestCommandsAndReplay(t *testing.T) {
	oldAdmin, oldPath, oldSettings, oldShutdown := adminChatID, settingsPath, settings, shutdownFunc
	t.Cleanup(func() {
		adminChatID, settingsPath, settings, shutdownFunc = oldAdmin, oldPath, oldSettings, oldShutdown
	})
	adminChatID, settingsPath, settings = 42, filepath.Join(t.TempDir(), "settings.json"), botSettings{StartupNotify: true}
	stops := 0
	shutdownFunc = func() { stops++ }
	var answer string
	requests := 0
	client := telegramStub(func(r *http.Request) string {
		if filepath.Base(r.URL.Path) == "getMe" {
			return `{"ok":true,"result":{"id":1,"username":"ExampleBot"}}`
		}
		requests++
		answer = r.FormValue("text")
		return ""
	})
	b, err := bot.New("1:test", bot.WithHTTPClient(time.Minute, client), bot.WithNotAsyncHandlers(), bot.WithDefaultHandler(defaultHandler))
	if err != nil {
		t.Fatal(err)
	}
	registerCommands(b)
	send := func(id int64, cmd, args string) {
		answer = ""
		b.ProcessUpdate(t.Context(), &models.Update{ID: id, Message: &models.Message{
			Chat: models.Chat{ID: -77}, From: &models.User{ID: 42}, Text: cmd + args,
			Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len(cmd)}},
		}})
	}
	send(1, "/help@examplebot", "")
	if !strings.Contains(answer, "Доступные команды") {
		t.Error("нет справки в группе")
	}
	before := requests
	send(2, "/help@otherbot", "")
	send(10, "/download@OtherBot", " https://127.0.0.1/film.mp4")
	if requests != before {
		t.Error("бот ответил на чужую команду или начал скачивание")
	}
	send(3, "/notify@examplebot", " да")
	send(4, "/shutdown", " сейчас")
	send(5, "/shutdown@otherbot", "")
	if !settings.StartupNotify || stops != 0 {
		t.Fatal("выполнена команда с аргументами или чужим именем")
	}
	path := settingsPath
	settingsPath = filepath.Join(path, "missing")
	send(6, "/notify", "")
	send(7, "/shutdown", "")
	if !settings.StartupNotify || stops != 0 || len(settings.HandledCommands) != 0 {
		t.Fatal("после ошибки записи команда выполнена или помечена обработанной")
	}
	settingsPath = path
	send(6, "/notify", "")
	send(7, "/shutdown", "")
	if settings.StartupNotify || stops != 1 {
		t.Fatal("обычные команды не выполнились")
	}
	settings = botSettings{StartupNotify: true}
	loadSettings()
	send(6, "/notify", "")
	send(7, "/shutdown", "")
	if settings.StartupNotify || stops != 1 {
		t.Error("после перезапуска повторно выполнены команды")
	}
	send(8, "/notify@ExampleBot", "")
	send(9, "/shutdown@examplebot", "")
	if !settings.StartupNotify || stops != 2 {
		t.Error("не обработаны новые команды для бота")
	}
}

func TestLogWaitsForSendSlot(t *testing.T) {
	oldAdmin, oldPath, oldSem := adminChatID, logPath, sendSem
	t.Cleanup(func() { adminChatID, logPath, sendSem = oldAdmin, oldPath, oldSem })
	adminChatID, logPath = 42, filepath.Join(t.TempDir(), "test.log")
	if err := os.WriteFile(logPath, []byte("тест"), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		sendSem = make(chan struct{}, 1)
		sendSem <- struct{}{}
		sent := 0
		b := testBot(t, func(r *http.Request) string {
			if filepath.Base(r.URL.Path) == "sendDocument" {
				sent++
			}
			return ""
		})
		update := &models.Update{Message: &models.Message{Chat: models.Chat{ID: 42}, From: &models.User{ID: 42}}}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		logCmd(ctx, b, update)
		go logCmd(t.Context(), b, update)
		synctest.Wait()
		if sent != 0 {
			t.Error("журнал отправлен одновременно с видео")
		}
		pauseChatFor(42, 5*time.Second)
		<-sendSem
		synctest.Wait()
		if sent != 0 || len(sendSem) != 0 {
			t.Error("не учтена пауза после ожидания слота")
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		logCmd(t.Context(), b, update)
		if sent != 1 || len(sendSem) != 0 {
			t.Error("после паузы журнал не отправлен ровно один раз")
		}
	})
}

func TestNoRetryWithoutAlternative(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"нет результата", `printf '137\n136\n' > format.txt`, "result.json"},
		{"неверный результат", `printf '137\n136\n' > format.txt; echo broken > result.json`, "invalid character"},
		{"до выбора дорожки", `echo 'ERROR: Postprocessing: ffmpeg failed';exit 1`, "ffmpeg failed"},
		{"единственная дорожка", `printf '137\n\n' > format.txt; echo 'ERROR: Postprocessing: ffmpeg failed';exit 1`, "ffmpeg failed"},
		{"отказ единственной дорожки", `printf '137\n\n' > format.txt; echo 'ERROR: unable to download video data: HTTP Error 403: Forbidden';exit 1`, "403"},
		{"отказ страницы", `echo 'ERROR: Unable to download webpage: HTTP Error 403: Forbidden';exit 1`, "403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubDownloader(t, "echo try >> ../tries\n"+tc.script)
			_, err := downloadVideoFormats(t.Context(), "https://example.invalid", nil, "")
			tries, readErr := os.ReadFile(filepath.Join(downloadDir, "tries"))
			if err == nil || !strings.Contains(err.Error(), tc.want) || readErr != nil || string(tries) != "try\n" {
				t.Fatalf("ошибка %v, попытки %q, чтение %v", err, tries, readErr)
			}
		})
	}
}
