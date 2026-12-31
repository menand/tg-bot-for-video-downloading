package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	maxFileSizeMB          = 50
	maxFileSize            = maxFileSizeMB * 1024 * 1024
	maxMessageLen          = 4096
	maxCaptionLen          = 1024
	downloadTimeout        = 10 * time.Minute
	maxConcurrentDownloads = 3
	maxLogSize             = 5 * 1024 * 1024
	maxYtDlpOutput         = 256 * 1024
	// качать фрагменты в несколько потоков: VK режет скорость одной связи —
	// замер на VK: ~1.5 МБ/с, с 8 потоками ~3.4 МБ/с
	maxConcurrentFragments = 8
)

var (
	urlRegex          = regexp.MustCompile(`(?i)https?://[^\s\v\p{Z}\x85]+`)
	envAssignment     = regexp.MustCompile(`^(?:export\s+)?([A-Za-z_][A-Za-z_0-9]*)\s*(?:=|:\s+)(.*)$`)
	envComment        = regexp.MustCompile(`[ \t]+#.*$`)
	instagramPostPath = regexp.MustCompile(`^/(p|reel|tv)/[A-Za-z0-9_-]+/?$`)
	vkOwnerID         = regexp.MustCompile(`^-?[1-9][0-9]*$`)
	vkVideoID         = regexp.MustCompile(`^[1-9][0-9]*$`)
	downloadDirName   = regexp.MustCompile(`^tg-video-[0-9]+$`)
	formatIDPattern   = regexp.MustCompile(`^[a-zA-Z0-9_.:@-]{1,128}$`)
	trackHTTPError    = regexp.MustCompile(`(?:unable to download video data|\[download\] got error): http error 40[34]\b`)
	// страница-агрегатор Яндекс.Видео: сам yt-dlp её не разбирает (его
	// экстрактор отстал от вёрстки) — источник достаём со страницы сами
	yandexVideoRe = regexp.MustCompile(`^(?i:https?://(?:www\.)?yandex\.\w{2,3}(?:\.(?:am|ge|il|tr))?)/video/(?:touch/)?(?:preview|watch)`)
	startTime     time.Time
	adminChatID   int64
	shutdownFunc  context.CancelFunc
	logPath       = "/data/bot.log"

	settingsPath               = "/data/bot-settings.json"
	downloadDir                = "/data/downloads"
	statsMu                    sync.Mutex
	statsAttempts, statsErrors int64

	perChatMu     sync.Mutex
	perChatActive = map[int64]struct{}{}
	chatPauses    = map[int64]time.Time{}
	timedPauses   = map[int64]time.Time{}
	busyReplies   = map[int64]struct{}{}

	allowedUserIDs map[int64]struct{} // пусто — скачивание доступно всем
)

type botSettings struct {
	StartupNotify   bool    `json:"startup_notify"`
	HandledCommands []int64 `json:"handled_commands,omitempty"`
}

var (
	settingsMu sync.Mutex
	settings   = botSettings{StartupNotify: true}
)

func loadSettings() {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Ошибка чтения настроек (%s): %v", settingsPath, err)
		}
		return
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		log.Printf("Ошибка парсинга настроек (%s): %v", settingsPath, err)
	}
}

func saveSettings() error {
	data, err := json.Marshal(settings)
	if err != nil {
		log.Printf("Ошибка сериализации настроек: %v", err)
		return err
	}
	if err := writeAtomic(settingsPath, data, nil); err != nil {
		log.Printf("Ошибка записи настроек (%s): %v", settingsPath, err)
		return err
	}
	return nil
}

// Для журнала открываем новый дескриптор до замены, чтобы при ошибке продолжить запись в старый.
func writeAtomic(path string, data []byte, writer *rotatingLogWriter) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".bot-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if writer == nil {
		return os.Rename(name, path)
	}
	next, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		next.Close()
		return err
	}
	old := writer.file
	writer.file = next
	return old.Close()
}

type downloadResult struct {
	filePath string
	duration time.Duration
	width    int
	height   int
}

type videoInfo struct {
	FilePath string  `json:"filepath"`
	Duration float64 `json:"duration"`
	Height   int     `json:"height"`
	Width    int     `json:"width"`
}

var downloadSem = make(chan struct{}, maxConcurrentDownloads)

// отправки видеофайлов сериализованы: библиотека (v1.33) буферизует multipart в памяти
// (пик ~3x размера файла), три параллельных отправки по 50 МБ ≈ 420 МБ heap —
// для VPS с 2 ГБ RAM это OOM
var sendSem = make(chan struct{}, 1)

var errVideoTooLarge = errors.New("видео превышает 50 MB")
var errInvalidVideo = errors.New("файл повреждён или не содержит видеодорожки")
var errDeliveryUnknown = errors.New("Telegram не подтвердил доставку файла")

type ytDlpUserError struct{ msg string }

func (e *ytDlpUserError) Error() string { return e.msg }

type rotatingLogWriter struct {
	mu   sync.Mutex
	file *os.File
	path string
}

func newRotatingLogWriter(path string) (*rotatingLogWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	return &rotatingLogWriter{file: f, path: path}, nil
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	info, err := w.file.Stat()
	if err != nil {
		return w.file.Write(p)
	}

	if info.Size()+int64(len(p)) > maxLogSize {
		if err := w.rotateLocked(); err != nil {
			fmt.Fprintf(os.Stderr, "rotatingLogWriter: ротация не удалась: %v\n", err)
		}
	}

	return w.file.Write(p)
}

func (w *rotatingLogWriter) rotateLocked() error {
	data, err := os.ReadFile(w.path)
	if err != nil {
		// файл не читается — не трогаем его: лучше превысить лимит, чем потерять лог
		return fmt.Errorf("чтение лога перед ротацией: %w", err)
	}
	keep := len(data) / 2
	for keep < len(data) && data[keep] != '\n' {
		keep++
	}
	if keep < len(data) {
		keep++
	}
	return writeAtomic(w.path, data[keep:], w)
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.file.Close()
}

func loadEnvFile() error {
	f, err := os.Open(".env")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	values := make(map[string]string)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		match := envAssignment.FindStringSubmatch(line)
		if match == nil || strings.ContainsRune(line, 0) {
			return fmt.Errorf("неверная запись в строке %d", n)
		}
		val := strings.TrimSpace(match[2])
		if len(val) > 0 && (val[0] == '"' || val[0] == '\'') {
			end := 1
			for end < len(val) && val[end] != val[0] {
				if val[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(val) {
				return fmt.Errorf("незакрытые кавычки в строке %d", n)
			}
			if tail := strings.TrimSpace(val[end+1:]); tail != "" && !strings.HasPrefix(tail, "#") {
				return fmt.Errorf("лишний текст после кавычек в строке %d", n)
			}
			val = val[1:end]
		} else {
			val = strings.TrimSpace(envComment.ReplaceAllString(match[2], ""))
		}
		values[match[1]] = val
	}
	if err := sc.Err(); err != nil {
		return err
	}
	for key, val := range values {
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, val); err != nil {
				return fmt.Errorf("не удалось установить %q: %w", key, err)
			}
		}
	}
	return nil
}

func ytDlpBin() string {
	if bin := os.Getenv("YT_DLP_BIN"); bin != "" {
		return bin
	}
	return "yt-dlp"
}

func ytDlpUserAgent() string {
	if ua := os.Getenv("YT_DLP_USER_AGENT"); ua != "" {
		return ua
	}
	return "Mozilla/5.0 (Windows NT 10.0; rv:131.0) Gecko/20100101 Firefox/131.0"
}

func parseAdminID(s string) int64 {
	if s == "" {
		return 0
	}
	id, err := strconv.ParseUint(s, 10, 63)
	if err != nil {
		log.Printf("ВНИМАНИЕ: ADMIN_CHAT_ID должен быть ID пользователя или 0 — админ-команды и уведомления отключены")
		return 0
	}
	return int64(id)
}

func isAdmin(userID int64) bool {
	return adminChatID != 0 && userID == adminChatID
}

func privateAdmin(userID, chatID int64) bool {
	return isAdmin(userID) && chatID == userID
}

func parseAllowedUserIDs(idsStr string) map[int64]struct{} {
	if idsStr == "" {
		log.Printf("ALLOWED_USER_IDS не задан — скачивание открыто для всех пользователей")
		return nil
	}
	ids := make(map[int64]struct{})
	for _, p := range strings.Split(idsStr, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		id, err := strconv.ParseInt(p, 10, 64)
		if err != nil || id <= 0 {
			log.Printf("ВНИМАНИЕ: ALLOWED_USER_IDS: %q не является положительным ID — пропускаю", p)
			continue
		}
		ids[id] = struct{}{}
	}
	if len(ids) == 0 {
		log.Printf("ВНИМАНИЕ: ALLOWED_USER_IDS задан, но ни один ID не распознан — скачивание доступно только админу")
	} else {
		log.Printf("Белый список пользователей: %d ID", len(ids))
	}
	return ids
}

func userAllowed(userID int64) bool {
	if allowedUserIDs == nil {
		return true
	}
	if isAdmin(userID) {
		return true
	}
	_, ok := allowedUserIDs[userID]
	return ok
}

// После освобождения чата запись защищает отложенное уведомление до конца отправки.
func chatPausedLocked(chatID int64) bool {
	until, pending := chatPauses[chatID]
	_, active := perChatActive[chatID]
	now := time.Now()
	return pending && !active || now.Before(until) || now.Before(timedPauses[chatID])
}

func acquireChatSlot(chatID int64) (acquired, paused bool) {
	perChatMu.Lock()
	defer perChatMu.Unlock()
	if chatPausedLocked(chatID) {
		return false, true
	}
	if _, ok := perChatActive[chatID]; ok {
		return false, false
	}
	perChatActive[chatID] = struct{}{}
	return true, false
}

func setChatPause(chatID int64, until time.Time) {
	perChatMu.Lock()
	defer perChatMu.Unlock()
	if until.IsZero() {
		delete(chatPauses, chatID)
	} else {
		chatPauses[chatID] = until
	}
}

func releaseChatSlot(chatID int64) {
	perChatMu.Lock()
	delete(perChatActive, chatID)
	perChatMu.Unlock()
}

// Ответ на фоновый запрос может прийти уже во время следующего скачивания.
func pauseChatFor(chatID int64, wait time.Duration) {
	until := time.Now().Add(wait)
	perChatMu.Lock()
	defer perChatMu.Unlock()
	if !until.After(timedPauses[chatID]) {
		return
	}
	timedPauses[chatID] = until
	time.AfterFunc(wait, func() {
		perChatMu.Lock()
		defer perChatMu.Unlock()
		if timedPauses[chatID] == until {
			delete(timedPauses, chatID)
		}
	})
}

func sendBusy(ctx context.Context, b *bot.Bot, chatID int64, text string) {
	perChatMu.Lock()
	_, sending := busyReplies[chatID]
	if sending || chatPausedLocked(chatID) {
		perChatMu.Unlock()
		return
	}
	busyReplies[chatID] = struct{}{}
	perChatMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply(ctx, b, chatID, text)
	perChatMu.Lock()
	delete(busyReplies, chatID)
	perChatMu.Unlock()
}

func removeDownloadDir(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("Не удалось удалить временный каталог %s: %v", dir, err)
	}
}

func cleanupOrphanTempDirs() error {
	if err := os.MkdirAll(downloadDir, 0700); err != nil {
		return err
	}
	root, err := os.Lstat(downloadDir)
	if err != nil {
		return err
	}
	if !root.IsDir() {
		return errors.New("каталог скачиваний не должен быть ссылкой")
	}
	entries, err := os.ReadDir(downloadDir)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		if !entry.IsDir() || !downloadDirName.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			log.Printf("Не удалось проверить временный каталог: %v", err)
			continue
		}
		if info.ModTime().Before(cutoff) {
			removeDownloadDir(filepath.Join(downloadDir, entry.Name()))
		}
	}
	return nil
}

type telegramClient struct {
	bot.HttpClient
	// Только последовательные запросы getUpdates обращаются к этому полю.
	onReady func()
}

func (c *telegramClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.HttpClient.Do(req)
	if err != nil || !strings.HasSuffix(req.URL.Path, "/getUpdates") || c.onReady == nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	// Возвращаем ответ библиотеке целиком, не подтверждая и не пропуская обновления.
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	var reply struct {
		OK     bool
		Result []json.RawMessage
	}
	if json.Unmarshal(data, &reply) == nil && reply.OK && reply.Result != nil {
		c.onReady()
		c.onReady = nil
	}
	return resp, nil
}

func botOptions(ytVer string) []bot.Option {
	opts := []bot.Option{
		bot.WithDefaultHandler(defaultHandler),
		bot.WithWorkers(10),
		bot.WithNotAsyncHandlers(),
		bot.WithShutdownGrace(30 * time.Second),
		// Дефолтный HTTP-клиент библиотеки имеет таймаут 1 минута — аплоад 50 МБ
		// на слабом канале VPS в него не укладывается. pollTimeout оставляем
		// дефолтным (long-poll getUpdates ~59с), клиенту даём запас на отправку.
		bot.WithHTTPClient(time.Minute, &telegramClient{
			HttpClient: &http.Client{Timeout: 5 * time.Minute},
			onReady: func() {
				log.Printf("Бот запущен (admin=%d, yt-dlp=%s) getUpdates OK", adminChatID, ytVer)
			},
		}),
		bot.WithErrorsHandler(func(err error) {
			if errors.Is(err, bot.ErrorUnauthorized) || errors.Is(err, bot.ErrorConflict) {
				log.Printf("[poll] Telegram отклонил getUpdates: %v", err)
				return
			}
			log.Printf("[TGBOT] [ERROR] %v", err)
		}),
	}

	if os.Getenv("BOT_DEBUG") == "1" {
		opts = append(opts, bot.WithDebug())
	}
	return opts
}

func main() {
	if err := loadEnvFile(); err != nil {
		log.Fatalf("Ошибка загрузки .env: %v", err)
	}

	logWriter, err := newRotatingLogWriter(logPath)
	if err != nil {
		log.Fatalf("Ошибка создания лог-файла: %v", err)
	}
	defer logWriter.Close()
	log.SetOutput(io.MultiWriter(os.Stderr, logWriter))
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		log.Fatal("Установите TELEGRAM_BOT_TOKEN в файле .env или в переменной окружения")
	}

	adminChatID = parseAdminID(os.Getenv("ADMIN_CHAT_ID"))

	allowedUserIDs = parseAllowedUserIDs(os.Getenv("ALLOWED_USER_IDS"))

	// PyInstaller-бинарь yt-dlp при холодном старте на слабом VPS распаковывается десятки секунд
	ytVer := ytDlpVersion(context.Background(), 60*time.Second)
	if ytVer == "неизвестно" {
		log.Fatalf("yt-dlp не найден или не работает (путь: %q). Установите yt-dlp или задайте YT_DLP_BIN", ytDlpBin())
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	shutdownFunc = cancel

	b, err := bot.New(token, botOptions(ytVer)...)
	if err != nil {
		log.Fatalf("Ошибка создания бота: %v", err)
	}

	loadSettings()
	if err := cleanupOrphanTempDirs(); err != nil {
		log.Fatalf("Ошибка подготовки каталога скачиваний: %v", err)
	}

	registerCommands(b)
	startBot(ctx, b, ytVer)
}

func registerCommands(b *bot.Bot) {
	for name, handler := range map[string]bot.HandlerFunc{
		"start": startCmd, "help": helpCmd, "myid": myidCmd, "stats": statsCmd,
		"status": statusCmd, "log": logCmd, "notify": settingsCmd, "shutdown": settingsCmd,
	} {
		b.RegisterHandler(bot.HandlerTypeMessageText, "/"+name, bot.MatchTypeExact, handler)
		b.RegisterHandler(bot.HandlerTypeMessageText, name, bot.MatchTypeCommandStartOnly, handler)
	}
}

func startBot(ctx context.Context, b *bot.Bot, ytVer string) {
	if adminChatID != 0 && settings.StartupNotify {
		noticeCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		reply(noticeCtx, b, adminChatID, fmt.Sprintf("Бот запускается\nyt-dlp: %s", ytVer))
		stop()
	}
	if ctx.Err() != nil {
		return
	}
	startTime = time.Now()
	noticesCtx, stopNotices := context.WithCancel(context.WithoutCancel(ctx))
	defer stopNotices()
	drain := make(chan struct{})
	var notices sync.WaitGroup
	if adminChatID != 0 {
		notices.Go(func() { sendOwnerNotices(noticesCtx, b, drain) })
	}
	b.Start(ctx)

	// После 30 секунд ожидания библиотека может вернуть управление до выхода обработчиков.
	// Очередь оставляем открытой для поздних отправителей.
	close(drain)
	timer := time.AfterFunc(5*time.Second, stopNotices)
	notices.Wait()
	timer.Stop()
	log.Println("Бот остановлен")
}

func senderID(update *models.Update) int64 {
	if update.Message != nil && update.Message.From != nil {
		return update.Message.From.ID
	}
	return 0
}

func senderInfo(update *models.Update) string {
	if update.Message == nil || update.Message.From == nil {
		return "Пользователь: неизвестен"
	}
	u := update.Message.From
	name := u.FirstName
	if u.LastName != "" {
		name += " " + u.LastName
	}
	nickSuffix := ""
	if u.Username != "" {
		nickSuffix = ", nick - @" + u.Username
	}
	return fmt.Sprintf("Пользователь: Имя - %s, id - %d%s", name, u.ID, nickSuffix)
}

func sendText(ctx context.Context, b *bot.Bot, chatID int64, text string) (*models.Message, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return b.SendMessage(ctx, &bot.SendMessageParams{ChatID: chatID, Text: limitText(text, maxMessageLen)})
}

func reply(ctx context.Context, b *bot.Bot, chatID int64, text string) {
	if time.Now().Before(chatPauseUntil(chatID)) {
		return
	}
	if _, err := sendText(ctx, b, chatID, text); err != nil {
		if wait := floodDelay(err); wait > 0 {
			pauseChatFor(chatID, wait)
		}
		log.Printf("[send] не удалось ответить в чат %d: %v", chatID, err)
	}
}

func startCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	log.Printf("[cmd] /start от %s (id=%d)", senderInfo(update), senderID(update))
	reply(ctx, b, update.Message.Chat.ID, "Привет! Я умею скачивать видео. Отправь ссылку на YouTube, VK, Instagram, TikTok или другой сайт — пришлю видео.\n\n/help — справка")
}

func helpCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	text := "Доступные команды:\n/help — справка\n/myid — узнать свой Telegram ID\n/start — приветствие\n\nИли отправь ссылку на видео — скачаю и пришлю файл."
	if isAdmin(senderID(update)) {
		text += "\n\nАдмин-команды:\n/log — получить лог-файл в личном чате\n/notify — вкл/выкл уведомление о запуске\n/shutdown — завершить процесс (в Docker бот перезапустится)\n/stats — статистика скачиваний\n/status — текущее состояние"
	}
	reply(ctx, b, update.Message.Chat.ID, text)
}

func myidCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	log.Printf("[cmd] /myid от %s (id=%d)", senderInfo(update), senderID(update))
	reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Твой Telegram ID: %d", senderID(update)))
}

func statsCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	if !isAdmin(senderID(update)) {
		return
	}
	statsMu.Lock()
	attempts, errs := statsAttempts, statsErrors
	statsMu.Unlock()
	successes := attempts - errs
	reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Статистика:\nПопыток: %d\nУспешно: %d\nОшибок: %d\nУспешность: %d%%\nВремя работы: %s",
		attempts, successes, errs, successRate(attempts, errs), formatUptimeShort(time.Since(startTime))))
}

func statusCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	if !isAdmin(senderID(update)) {
		return
	}
	active := len(downloadSem)
	ytVer := ytDlpVersion(ctx, 5*time.Second)
	reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Состояние:\nАктивных скачиваний: %d/%d\nyt-dlp: %s\nUptime: %s",
		active, maxConcurrentDownloads, ytVer, formatUptimeShort(time.Since(startTime))))
}

func logCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.Message == nil || !privateAdmin(senderID(update), update.Message.Chat.ID) {
		return
	}
	if time.Now().Before(chatPauseUntil(update.Message.Chat.ID)) {
		return
	}
	select {
	case sendSem <- struct{}{}:
		defer func() { <-sendSem }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil || time.Now().Before(chatPauseUntil(update.Message.Chat.ID)) {
		return
	}
	log.Printf("[cmd] /log запрошен админом")

	content, err := os.ReadFile(logPath)
	if err != nil {
		reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Ошибка чтения лога: %v", err))
		return
	}

	if len(content) == 0 {
		reply(ctx, b, update.Message.Chat.ID, "Лог-файл пуст.")
		return
	}

	filename := fmt.Sprintf("bot-%s.log", time.Now().Format("2006-01-02_15-04-05"))
	_, err = b.SendDocument(ctx, &bot.SendDocumentParams{
		ChatID:   update.Message.Chat.ID,
		Document: &models.InputFileUpload{Filename: filename, Data: bytes.NewReader(content)},
		Caption:  fmt.Sprintf("Лог бота (%s)", formatFileSize(int64(len(content)))),
	})
	if wait := floodDelay(err); wait > 0 {
		pauseChatFor(update.Message.Chat.ID, wait)
	}
	if err != nil {
		log.Printf("Ошибка отправки лога: %v", err)
		reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Не удалось отправить лог-файл: %v", err))
	}
}

func settingsCmd(ctx context.Context, b *bot.Bot, update *models.Update) {
	if !isAdmin(senderID(update)) {
		return
	}
	msg := update.Message
	// Длина команды с именем бота одинакова в ASCII и в единицах UTF-16 Telegram.
	for _, entity := range msg.Entities {
		if entity.Type == models.MessageEntityTypeBotCommand && entity.Offset == 0 && entity.Length != len(msg.Text) {
			return
		}
	}
	shutdown := strings.HasPrefix(msg.Text, "/shutdown")
	settingsMu.Lock()
	if slices.Contains(settings.HandledCommands, update.ID) {
		settingsMu.Unlock()
		return
	}
	previous := settings
	// После перезапуска может вернуться вся последняя порция getUpdates.
	const batchSize = 100
	recent := previous.HandledCommands
	settings.HandledCommands = append([]int64{update.ID}, recent[:min(batchSize-1, len(recent))]...)
	if !shutdown {
		settings.StartupNotify = !settings.StartupNotify
	}
	err := saveSettings()
	if err != nil {
		settings = previous
	}
	enabled := settings.StartupNotify
	settingsMu.Unlock()

	if err != nil {
		reply(ctx, b, msg.Chat.ID, fmt.Sprintf("Команда не выполнена. Не удалось сохранить настройки: %v", err))
		return
	}
	if shutdown {
		reply(ctx, b, msg.Chat.ID, "Завершаю процесс. В Docker с автоматическим перезапуском бот запустится снова.")
		log.Println("Запрошена остановка через /shutdown")
		shutdownFunc()
		return
	}

	state := "выключено"
	if enabled {
		state = "включено"
	}
	reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Уведомление о запуске бота: %s", state))
	log.Printf("[cmd] /notify: уведомление о запуске %s", state)
}

func defaultHandler(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.Message == nil {
		return
	}

	// Команды с нашим именем уже обработаны в registerCommands.
	for _, e := range update.Message.Entities {
		if e.Type == models.MessageEntityTypeBotCommand && e.Offset == 0 && e.Length > 0 &&
			e.Length <= len(update.Message.Text) && strings.Contains(update.Message.Text[:e.Length], "@") {
			return
		}
	}

	text := strings.TrimSpace(update.Message.Text)
	if text == "" {
		return
	}

	if url := extractFirstURL(text); url != "" {
		uid := senderID(update)
		if !userAllowed(uid) {
			log.Printf("[access] отказ: %s, url=%s", senderInfo(update), url)
			reply(ctx, b, update.Message.Chat.ID, fmt.Sprintf("Это приватный бот, скачивание недоступно. Твой ID: %d — попроси владельца открыть доступ.", uid))
			return
		}
		log.Printf("—————————")
		log.Printf("[url] %s запросил скачивание: %s", senderInfo(update), url)
		handleVideoURL(ctx, b, update.Message.Chat.ID, uid, senderInfo(update), url)
		return
	}

	log.Printf("[msg] от %s (id=%d): %q", senderInfo(update), senderID(update), text)
	reply(ctx, b, update.Message.Chat.ID, "Отправь ссылку на видео (YouTube, VK, Instagram, TikTok и др.) — я скачаю и пришлю файл. Или используй /help.")
}

func successRate(dl, errs int64) int64 {
	if dl == 0 {
		return 100
	}
	return (dl - errs) * 100 / dl
}

func ytDlpVersion(parent context.Context, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, ytDlpBin(), "--version").Output()
	if err != nil {
		return "неизвестно"
	}
	return strings.TrimSpace(string(out))
}

func durationParts(d time.Duration) (hours, minutes, seconds time.Duration) {
	d = d.Round(time.Second)
	return d / time.Hour, d / time.Minute % 60, d / time.Second % 60
}

func formatUptimeShort(d time.Duration) string {
	h, m, s := durationParts(d)
	if h > 0 {
		return fmt.Sprintf("%dч %dм", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dм %dс", m, s)
	}
	return fmt.Sprintf("%dс", s)
}

func extractFirstURL(text string) string {
	match := urlRegex.FindStringIndex(text)
	if match == nil {
		return ""
	}
	raw := strings.TrimRight(text[match[0]:match[1]], ".,;:!?")
	extra := strings.Count(raw, ")") - strings.Count(raw, "(")
	// Снимаем вложенные пары снаружи внутрь, сохраняя скобки в самой ссылке.
	prefix := text[:match[0]]
	wrappers := strings.TrimPrefix(prefix, strings.TrimRight(prefix, "(«“„\"'"))
	quotes := map[rune]string{'«': "»", '“': "”", '„': "“", '"': "\"", '\'': "'"}
	trimParens := func() {
		for extra > 0 && strings.HasSuffix(raw, ")") {
			raw = strings.TrimRight(raw[:len(raw)-1], ".,;:!?")
			extra--
		}
	}
	trimParens()
	for _, open := range wrappers {
		raw = strings.TrimSuffix(raw, quotes[open])
		trimParens()
	}
	scheme, rest, _ := strings.Cut(raw, ":")
	return strings.ToLower(scheme) + ":" + rest
}

func isTransientErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"connection reset",
		"connection refused",
		"i/o timeout",
		"no such host",
		"tls handshake",
		"temporarily unavailable",
		"eof",
		"timeout",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func retryOnTransient(ctx context.Context, attempts int, retryable func(error) bool, fn func() error) error {
	for i := 0; i < attempts; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := fn()
		if err == nil || i+1 == attempts || !retryable(err) {
			return err
		}

		// flood-wait от Telegram: ждём столько, сколько просят, вместо фиксированной паузы
		wait := time.Duration(i+1) * time.Second
		if delay := floodDelay(err); delay > 0 {
			wait = delay
			log.Printf("[retry] %d/%d: пауза Telegram %s", i+1, attempts, wait)
		} else {
			log.Printf("[retry] %d/%d после транзиентной ошибки: %v", i+1, attempts, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil
}

func limitText(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}

func sendTextWithRetry(ctx context.Context, b *bot.Bot, chatID int64, text string) error {
	err := retryOnTransient(ctx, 3, func(err error) bool {
		return floodDelay(err) > 0 || isTransientErr(err)
	}, func() error {
		if err := waitForChat(ctx, chatID); err != nil {
			return err
		}
		_, e := sendText(ctx, b, chatID, text)
		if wait := floodDelay(e); wait > 0 {
			pauseChatFor(chatID, wait)
		}
		return e
	})
	if err != nil {
		log.Printf("[send] SendMessage не ушло (chatID=%d): %v", chatID, err)
	}
	return err
}

// sanitizeNotifyText убирает управляющие символы и невидимые разделители/bidi-метки,
// чтобы пользовательские данные (URL, имя) не подделывали вид уведомления в чате админа
func sanitizeNotifyText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return '_'
		case r == '\u2028' || r == '\u2029' || r == '\u200E' || r == '\u200F':
			return '_'
		case r >= '\u202A' && r <= '\u202E':
			return '_'
		case r >= '\u2066' && r <= '\u2069':
			return '_'
		}
		return r
	}, s)
}

func downloadNotice(header, requester, url, details string) string {
	prefix := header + "\n👤 " + sanitizeNotifyText(requester) + "\n🔗 "
	space := maxMessageLen - utf8.RuneCountInString(prefix) - 1
	if space < 2 {
		return limitText(prefix, maxMessageLen)
	}
	// Укорачиваем ссылку только если всё сообщение не помещается.
	details = limitText(sanitizeNotifyText(details), max(space/2, space-utf8.RuneCountInString(url)))
	return prefix + limitText(sanitizeNotifyText(url), space-utf8.RuneCountInString(details)) + "\n" + details
}

func downloadNotifyText(requester, url, filename string, size int64, duration time.Duration) string {
	return downloadNotice("📥 Новое скачивание", requester, url,
		fmt.Sprintf("📹 %s — %s, %s", filename, formatFileSize(size), formatDuration(duration)))
}

// downloadFailNotifyText формирует текст уведомления владельцу о неудачной попытке
func downloadFailNotifyText(requester, url, reason string) string {
	return downloadNotice("⚠️ Не удалось скачать", requester, url, "❌ "+reason)
}

// Один отправитель ждёт паузу владельца, не занимая обработчики сообщений.
var ownerNotices = make(chan string, 32)

func notifyOwner(uid int64, text string) {
	if adminChatID == 0 || uid == adminChatID {
		return
	}
	select {
	case ownerNotices <- text:
	default:
		log.Printf("[send] очередь уведомлений владельцу заполнена, пропущено: %s", text)
	}
}

func sendOwnerNotices(ctx context.Context, b *bot.Bot, drain <-chan struct{}) {
	for ctx.Err() == nil {
		var text string
		select {
		case <-ctx.Done():
			return
		case text = <-ownerNotices:
		case <-drain:
			if len(ownerNotices) == 0 {
				return
			}
			text = <-ownerNotices
		}
		sendTextWithRetry(ctx, b, adminChatID, text)
	}
}

func chatPauseUntil(chatID int64) time.Time {
	perChatMu.Lock()
	defer perChatMu.Unlock()
	until := chatPauses[chatID]
	if timed := timedPauses[chatID]; timed.After(until) {
		return timed
	}
	return until
}

func waitForChat(ctx context.Context, chatID int64) error {
	for {
		wait := time.Until(chatPauseUntil(chatID))
		if wait <= 0 {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func waitForSend(ctx context.Context, until time.Time) error {
	wait := time.Until(until)
	if wait <= 0 {
		return nil
	}
	if wait > time.Minute {
		return &bot.TooManyRequestsError{
			Message:    "Telegram ограничил отправку",
			RetryAfter: int((wait + time.Second - 1) / time.Second),
		}
	}
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func retryUpload(err error) bool {
	if delay := floodDelay(err); delay > 0 {
		return delay <= time.Minute
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func sendVideoFile(ctx context.Context, b *bot.Bot, chatID int64, caption string, result *downloadResult) error {
	filename := filepath.Base(result.filePath)

	asDocument := false
	send := func() error {
		for {
			select {
			case sendSem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			// Пока файл ждал слот, предупреждение о занятости могло получить 429.
			until := chatPauseUntil(chatID)
			if !time.Now().Before(until) {
				break
			}
			<-sendSem
			if err := waitForSend(ctx, until); err != nil {
				return err
			}
		}
		defer func() { <-sendSem }()
		f, err := os.Open(result.filePath)
		if err != nil {
			return err
		}
		defer f.Close()
		file := &models.InputFileUpload{Filename: filename, Data: f}
		var sent *models.Message
		if asDocument {
			sent, err = b.SendDocument(ctx, &bot.SendDocumentParams{
				ChatID: chatID, Document: file, Caption: caption,
			})
		} else {
			sent, err = b.SendVideo(ctx, &bot.SendVideoParams{
				ChatID:            chatID,
				Video:             file,
				Caption:           caption,
				Duration:          int(result.duration.Seconds()),
				Width:             result.width,
				Height:            result.height,
				SupportsStreaming: true,
			})
		}
		if err == nil && (sent == nil || sent.ID <= 0) {
			return errDeliveryUnknown
		}
		if wait := floodDelay(err); wait > 0 {
			setChatPause(chatID, time.Now().Add(wait))
		} else if err != nil && ctx.Err() == nil {
			// Если сервер принял файл, а ответ потерялся, повтор создаст дубликат.
			var migrate *bot.MigrateError
			if !retryUpload(err) && !errors.Is(err, bot.ErrorBadRequest) && !errors.Is(err, bot.ErrorForbidden) &&
				!errors.Is(err, bot.ErrorUnauthorized) && !errors.Is(err, bot.ErrorNotFound) &&
				!errors.Is(err, bot.ErrorConflict) && !errors.As(err, &migrate) {
				return fmt.Errorf("%w: %w", errDeliveryUnknown, err)
			}
		}
		return err
	}

	err := retryOnTransient(ctx, 2, retryUpload, send)
	if !errors.Is(err, bot.ErrorBadRequest) || ctx.Err() != nil {
		return err
	}
	reason := strings.ToLower(err.Error())
	for _, marker := range []string{"video_content_type", "video_file_invalid", "invalid video", "wrong file type", "failed to process", "video format", "wrong video file"} {
		if strings.Contains(reason, marker) {
			log.Printf("[send] видео не ушло: %v, пробую документом", err)
			asDocument = true
			return retryOnTransient(ctx, 2, retryUpload, send)
		}
	}
	return err
}

func floodDelay(err error) time.Duration {
	var flood *bot.TooManyRequestsError
	if errors.As(err, &flood) {
		return time.Duration(max(1, flood.RetryAfter)) * time.Second
	}
	return 0
}

func notifyAfterFlood(ctx context.Context, b *bot.Bot, chatID int64, status *models.Message, text string) {
	text = limitText(text, maxMessageLen)
	send := func() error {
		if status != nil {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := b.EditMessageText(attempt, &bot.EditMessageTextParams{
				ChatID: chatID, MessageID: status.ID, Text: text,
			})
			cancel()
			if err == nil || floodDelay(err) > 0 {
				return err
			}
			status = nil
			if err := waitForChat(ctx, chatID); err != nil {
				return err
			}
		}
		_, err := sendText(ctx, b, chatID, text)
		return err
	}
	defer setChatPause(chatID, time.Time{})
	// После последнего 429 выдерживаем паузу, даже если больше не отправляем.
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		if waitForChat(ctx, chatID) != nil || attempt > maxAttempts {
			return
		}
		err := send()
		if err == nil || ctx.Err() != nil {
			return
		}
		wait := floodDelay(err)
		if wait == 0 && attempt < maxAttempts && isTransientErr(err) {
			wait = time.Duration(attempt) * time.Second
		}
		if wait == 0 || attempt == maxAttempts {
			log.Printf("[send] не удалось сообщить об ошибке после паузы (chatID=%d): %v", chatID, err)
		}
		if wait == 0 {
			return
		}
		setChatPause(chatID, time.Now().Add(wait))
	}
}

func deleteStatus(ctx context.Context, b *bot.Bot, chatID int64, messageID int) {
	var remove func(bool)
	remove = func(retry bool) {
		if ctx.Err() != nil {
			return
		}
		// Пока таймер ждал, другой запрос мог продлить паузу в этом чате.
		if wait := time.Until(chatPauseUntil(chatID)); wait > 0 {
			time.AfterFunc(wait, func() { remove(retry) })
			return
		}
		timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := b.DeleteMessage(timeout, &bot.DeleteMessageParams{ChatID: chatID, MessageID: messageID})
		if wait := floodDelay(err); wait > 0 {
			pauseChatFor(chatID, wait)
			if retry {
				time.AfterFunc(wait, func() { remove(false) })
			}
		}
	}
	remove(true)
}

func handleVideoURL(ctx context.Context, b *bot.Bot, chatID int64, uid int64, requester, url string) {
	if acquired, paused := acquireChatSlot(chatID); !acquired {
		if paused {
			return
		}
		log.Printf("[download] отклонён: per-chat limit (chatID=%d, url=%s)", chatID, url)
		sendBusy(ctx, b, chatID, "У тебя уже идёт скачивание, дождись его завершения.")
		return
	}
	select {
	case downloadSem <- struct{}{}:
	default:
		releaseChatSlot(chatID)
		log.Printf("[download] отклонён: semaphore полон (url=%s)", url)
		sendBusy(ctx, b, chatID, "Слишком много одновременных скачиваний, попробуй позже.")
		return
	}
	var statusMsg *models.Message
	var resumeAt time.Time
	var notification string
	var failureText string
	delivered := false
	defer func() {
		<-downloadSem
		cancelled := !delivered && ctx.Err() != nil
		if cancelled || delivered {
			resumeAt = time.Time{}
		}
		setChatPause(chatID, resumeAt)
		releaseChatSlot(chatID)
		if cancelled {
			return
		}
		statsMu.Lock()
		statsAttempts++
		if !delivered {
			statsErrors++
		}
		statsMu.Unlock()
		if !resumeAt.IsZero() {
			if failureText == "" {
				failureText = "Telegram ограничил отправку. Не удалось выполнить запрос, пришли ссылку ещё раз."
				notification = downloadFailNotifyText(requester, url, "Telegram ограничил отправку")
			}
			go notifyAfterFlood(ctx, b, chatID, statusMsg, failureText)
		} else if statusMsg != nil {
			deleteStatus(ctx, b, chatID, statusMsg.ID)
		}
		if notification != "" {
			notifyOwner(uid, notification)
		}
	}()

	log.Printf("[download] начало: url=%s", url)

	statusMsg, statusErr := sendText(ctx, b, chatID, "Начинаю скачивание…")
	if statusErr != nil {
		// библиотека возвращает non-nil Message даже при ошибке — обнуляем,
		// иначе EditMessageText/DeleteMessage будут бить в message_id=0
		log.Printf("[download] статус-сообщение не отправлено: %v", statusErr)
		statusMsg = nil
		if wait := floodDelay(statusErr); wait > 0 {
			resumeAt = time.Now().Add(wait)
			return
		}
		var migrate *bot.MigrateError
		if errors.Is(statusErr, bot.ErrorForbidden) || errors.Is(statusErr, bot.ErrorUnauthorized) ||
			errors.As(statusErr, &migrate) || errors.Is(statusErr, bot.ErrorBadRequest) &&
			strings.Contains(strings.ToLower(statusErr.Error()), "chat not found") {
			notification = downloadFailNotifyText(requester, url, "Telegram отклонил сообщение о начале скачивания: "+statusErr.Error())
			return
		}
	}
	checkChatPause := func() {
		if until := chatPauseUntil(chatID); until.After(resumeAt) {
			resumeAt = until
		}
	}
	setStatus := func(text string) {
		checkChatPause()
		if statusMsg == nil || time.Now().Before(resumeAt) {
			return
		}
		editCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := b.EditMessageText(editCtx, &bot.EditMessageTextParams{
			ChatID: chatID, MessageID: statusMsg.ID, Text: text,
		})
		if wait := floodDelay(err); wait > 0 {
			log.Printf("[send] обновление статуса ограничено Telegram: %v", err)
			resumeAt = time.Now().Add(wait)
			setChatPause(chatID, resumeAt)
		}
	}
	// Медленный Telegram не должен останавливать чтение stdout и stderr загрузчика.
	progress := make(chan string, 1)
	var edits sync.WaitGroup
	edits.Go(func() {
		var lastText string
		var lastAt time.Time
		for text := range progress {
			if text != lastText && time.Since(lastAt) >= 2*time.Second {
				lastText, lastAt = text, time.Now()
				setStatus(text)
			}
		}
	})
	onProgress := func(percent, downloaded, total, speed string) {
		sizePart := downloaded
		if total != "" && total != "N/A" {
			sizePart = downloaded + "/" + total
		}
		text := "Скачиваю: " + percent + "  " + sizePart
		if speed != "" && speed != "N/A" {
			text += "  " + speed
		}
		text = strings.ReplaceAll(text, "iB", "B")
		select {
		case progress <- text:
		default:
		}
	}

	dlStart := time.Now()
	result, err := downloadVideo(ctx, url, onProgress, privateAdmin(uid, chatID))
	downloadDuration := time.Since(dlStart)
	close(progress)
	edits.Wait()
	if result != nil {
		defer removeDownloadDir(filepath.Dir(result.filePath))
	}
	reportFailure := func(text, reason string) {
		notification = downloadFailNotifyText(requester, url, reason)
		failureText = text
		checkChatPause()
		if time.Now().Before(resumeAt) {
			return
		}
		resumeAt = time.Time{}
		_, err := sendText(ctx, b, chatID, text)
		if wait := floodDelay(err); wait > 0 {
			resumeAt = time.Now().Add(wait)
		} else if ctx.Err() == nil && isTransientErr(err) {
			resumeAt = time.Now().Add(time.Second)
		} else if err != nil {
			log.Printf("[send] не удалось сообщить об ошибке (chatID=%d): %v", chatID, err)
		}
	}

	if errors.Is(err, context.Canceled) {
		// остановка бота: сообщения уже не дойдут, в статистику не считаем
		log.Printf("[download] отменено: url=%s", url)
		return
	}

	if err != nil {
		log.Printf("[download] ошибка: url=%s за=%s err=%v", url, downloadDuration.Round(time.Millisecond), err)

		userMsg := "Не удалось скачать видео. Проверь ссылку и доступность ролика (приватное, регион и т.д.)."
		var ytErr *ytDlpUserError
		switch {
		case errors.Is(err, errVideoTooLarge):
			userMsg = "Видео больше 50 МБ — Telegram не примет такой размер ни в одном качестве. Попробуй другое."
		case errors.Is(err, context.DeadlineExceeded):
			userMsg = "Скачивание не уложилось в лимит 10 минут. Попробуй ролик покороче."
		case errors.As(err, &ytErr):
			userMsg = "Не удалось скачать: " + ytErr.msg
		}

		reportFailure(userMsg, userMsg)
		return
	}

	info, err := os.Stat(result.filePath)
	if err != nil {
		log.Printf("[download] ошибка stat: url=%s err=%v", url, err)
		reportFailure("Не удалось получить информацию о файле.", "внутренняя ошибка: файл не найден после скачивания")
		return
	}

	log.Printf("[download] файл: url=%s name=%s size=%s duration=%s за=%s",
		url, filepath.Base(result.filePath), formatFileSize(info.Size()),
		formatDuration(result.duration), downloadDuration.Round(time.Millisecond))

	if info.Size() > maxFileSize {
		log.Printf("[download] файл слишком большой: url=%s size=%s", url, formatFileSize(info.Size()))
		reportFailure("Файл получился больше 50 МБ — Telegram не примет такой размер. Попробуй другую ссылку или качество.", "файл получился больше 50 МБ")
		return
	}

	filename := filepath.Base(result.filePath)
	sizeStr := formatFileSize(info.Size())
	durationStr := formatDuration(result.duration)
	downloadTimeStr := formatDuration(downloadDuration)

	resStr := ""
	if result.width > 0 && result.height > 0 {
		resStr = fmt.Sprintf("\n🖥 Разрешение: %dx%d", result.width, result.height)
	}

	caption := fmt.Sprintf("📹 %s\n⏱ Длительность: %s%s\n💾 Размер: %s\n⚡ Обработано за: %s",
		filename, durationStr, resStr, sizeStr, downloadTimeStr)
	caption = truncateUTF8(caption, maxCaptionLen)

	setStatus("Отправляю видео…")
	if waitForSend(ctx, resumeAt) != nil {
		return
	}
	resumeAt = time.Time{}
	err = sendVideoFile(ctx, b, chatID, caption, result)
	if err != nil {
		log.Printf("[send] отправка не удалась: url=%s err=%v", url, err)
		if wait := floodDelay(err); wait > 0 {
			resumeAt = time.Now().Add(wait)
			return
		}
		if errors.Is(err, errDeliveryUnknown) {
			reportFailure("Telegram не подтвердил доставку. Если файл не появился в чате, пришли ссылку ещё раз.", errDeliveryUnknown.Error())
			return
		}
		reportFailure("Скачал файл, но не получилось отправить.", "скачал, но не удалось отправить файл")
	} else {
		delivered = true
		log.Printf("[send] успешно: url=%s size=%s", url, sizeStr)
		notification = downloadNotifyText(requester, url, filename, info.Size(), result.duration)
	}
}

func formatFileSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}

	div := int64(unit)
	exp := 0
	for bytes >= div*unit && exp < 3 {
		div *= unit
		exp++
	}

	whole := bytes / div
	frac := (bytes % div) * 10 / div
	units := []string{"KB", "MB", "GB", "TB"}

	if frac > 0 {
		return fmt.Sprintf("%d.%d %s", whole, frac, units[exp])
	}
	return fmt.Sprintf("%d %s", whole, units[exp])
}

func formatDuration(d time.Duration) string {
	h, m, s := durationParts(d)
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func probeVideo(parent context.Context, result *downloadResult) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	err := probeStream(ctx, result, false)
	if parent.Err() != nil {
		return parent.Err()
	}
	if ctx.Err() != nil {
		return errors.New("ffprobe не завершил проверку видео за 30 секунд")
	}
	return err
}

func probeStream(ctx context.Context, result *downloadResult, ignoreEdits bool) error {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "V:0",
		"-ignore_editlist", strconv.FormatBool(ignoreEdits),
		"-count_packets",
		"-show_entries", "stream=codec_type,nb_read_packets,nb_frames:format=format_name,duration:format_tags=major_brand",
		"-show_error", "-of", "json", result.filePath,
	)
	// При обрыве потока ffprobe может завершиться успешно и сообщить об ошибке только в stderr.
	var truncated bool
	diagnostics := &lineWriter{emit: func(line string) {
		if strings.Contains(line, "partial file") || strings.Contains(line, "File ended prematurely") {
			truncated = true
		}
	}}
	cmd.Stderr = diagnostics
	output, err := cmd.Output()
	diagnostics.flush()
	if errors.Is(err, exec.ErrNotFound) {
		log.Printf("[ffprobe] программа не установлена, пропускаю проверку видео")
		return nil
	}
	if truncated {
		return errInvalidVideo
	}
	if err != nil {
		// AVERROR_INVALIDDATA означает повреждённый файл, а не сбой запуска ffprobe.
		var failure struct{ Error struct{ Code int } }
		if json.Unmarshal(output, &failure) == nil && failure.Error.Code == -1094995529 {
			return errInvalidVideo
		}
		return fmt.Errorf("ffprobe не смог прочитать видео: %w", err)
	}
	var meta struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Packets   int    `json:"nb_read_packets,string"`
			Frames    int    `json:"nb_frames,string"`
		}
		Format struct {
			Name     string `json:"format_name"`
			Duration string
			Tags     struct {
				MajorBrand string `json:"major_brand"`
			}
		}
	}
	if err := json.Unmarshal(output, &meta); err != nil {
		return fmt.Errorf("ошибка разбора ffprobe: %w", err)
	}
	if len(meta.Streams) == 0 || meta.Streams[0].CodecType != "video" || meta.Streams[0].Packets < 1 {
		return errInvalidVideo
	}
	// ffprobe считает одиночную картинку видеопотоком из одного пакета.
	if meta.Streams[0].Packets == 1 {
		switch meta.Format.Name {
		case "image2", "image2pipe", "gif", "apng":
			return errInvalidVideo
		}
		if strings.HasSuffix(meta.Format.Name, "_pipe") || meta.Format.Tags.MajorBrand == "avif" {
			return errInvalidVideo
		}
	}
	if seconds, err := strconv.ParseFloat(meta.Format.Duration, 64); result.duration == 0 && err == nil && seconds > 0 {
		result.duration = time.Duration(seconds * float64(time.Second))
	}
	// При обрыве между пакетами нет ошибки. Исключаем влияние монтажа, сохраняя длительность показа.
	if meta.Streams[0].Packets < meta.Streams[0].Frames && slices.Contains(strings.Split(meta.Format.Name, ","), "mp4") {
		if ignoreEdits {
			return errInvalidVideo
		}
		return probeStream(ctx, result, true)
	}
	return nil
}

type progressFunc func(percent, downloaded, total, speed string)

// lineWriter режет поток на строки и передаёт их в emit построчно
type lineWriter struct {
	buf  []byte
	emit func(line string)
}

func (lw *lineWriter) Write(p []byte) (int, error) {
	lw.buf = append(lw.buf, p...)
	for {
		i := bytes.IndexByte(lw.buf, '\n')
		if i < 0 {
			break
		}
		lw.emit(strings.TrimSuffix(string(lw.buf[:i]), "\r"))
		lw.buf = lw.buf[i+1:]
	}
	// ffmpeg пишет прогресс через \r без \n — не даём буферу расти бесконечно
	if len(lw.buf) > 64*1024 {
		lw.emit(string(lw.buf))
		lw.buf = nil
	}
	return len(p), nil
}

func (lw *lineWriter) flush() {
	if len(lw.buf) > 0 {
		lw.emit(strings.TrimSuffix(string(lw.buf), "\r"))
		lw.buf = nil
	}
}

// При неизвестной длине ответа yt-dlp не всегда соблюдает --max-filesize.
func checkDownloadSize(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var total int64
	for _, entry := range entries {
		info, err := entry.Info()
		if os.IsNotExist(err) { // фрагмент уже склеен или переименован
			continue
		}
		if err != nil {
			return err
		}
		total += info.Size()
		// При склейке исходные дорожки и готовый файл временно лежат рядом.
		if info.Size() > maxFileSize || total > 120<<20 {
			return errVideoTooLarge
		}
	}
	return nil
}

func runYtDlpDownload(ctx context.Context, dir string, args []string, onProgress progressFunc) (string, error) {
	var outputBuf bytes.Buffer
	var outputMu sync.Mutex
	var tooLarge bool
	var errorText string

	emit := func(line string) {
		if strings.HasPrefix(line, "PROG:") && onProgress != nil {
			parts := strings.SplitN(strings.TrimPrefix(line, "PROG:"), "|", 4)
			if len(parts) == 4 {
				onProgress(
					strings.TrimSpace(parts[0]),
					strings.TrimSpace(parts[1]),
					strings.TrimSpace(parts[2]),
					strings.TrimSpace(parts[3]),
				)
			}
			return
		}
		outputMu.Lock()
		trimmed := strings.TrimSpace(line)
		if msg, ok := strings.CutPrefix(trimmed, "ERROR:"); ok && errorText == "" {
			errorText = strings.TrimSpace(msg)
		}
		if strings.HasPrefix(trimmed, "[download] File is larger than max-filesize") {
			tooLarge = true
		}
		if outputBuf.Len() < maxYtDlpOutput { // защита от бесконечного прогресс-спама в памяти
			outputBuf.WriteString(line)
			outputBuf.WriteByte('\n')
		}
		outputMu.Unlock()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, ytDlpBin(), args...)
	// Отменяем вместе с ffmpeg и другими потомками загрузчика.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stdoutW := &lineWriter{emit: emit}
	stderrW := &lineWriter{emit: emit}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	// если yt-dlp оставил живых потомков (ffmpeg), держащих пайпы, — не ждать их вечно
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var err error
watch:
	for {
		select {
		case err = <-done:
			break watch
		case <-ticker.C:
			if err = checkDownloadSize(dir); err != nil {
				cancel()
				<-done
				break watch
			}
		}
	}
	stdoutW.flush()
	stderrW.flush()
	// При аварии загрузчика Wait возвращает ExitError даже при зависших потомках.
	if err != nil {
		if killErr := cmd.Cancel(); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
			log.Printf("[yt-dlp] не удалось завершить группу процессов: %v", killErr)
		}
	}
	if tooLarge {
		err = errVideoTooLarge
	} else if err != nil && errorText != "" && !errors.Is(err, errVideoTooLarge) {
		if strings.HasPrefix(errorText, "Postprocessing:") && strings.Contains(errorText, "Invalid data found when processing input") {
			err = errInvalidVideo
		} else {
			err = &ytDlpUserError{msg: errorText}
		}
	}

	return outputBuf.String(), err
}

var youtubeID = regexp.MustCompile(`^[a-zA-Z0-9_-]{11}$`)
var encodedSourceRe = regexp.MustCompile(`(?i)(?:^|[\s"'<>(=#])((?:%3ciframe\b|(?:https?%3a)?%2f%2f)[^"'<>\s&]*)`)
var playerRe = regexp.MustCompile(`(?i)(?:<iframe\b[^>]*?\s+src\s*=\s*|["']embedUrl["']\s*:\s*)["']([^"'<>]+)["']`)
var escapedURLRe = regexp.MustCompile(`["'][^"'<>\s]*\\[^"'<>\s]*["']`)

func vkSourceURL(oid, id string) string {
	if !vkOwnerID.MatchString(oid) || !vkVideoID.MatchString(id) {
		return ""
	}
	return "https://vkvideo.ru/video" + oid + "_" + id
}

const rutubeTail = `(?:/?\?([^#"'\s<>\\]*))?(?:$|[/?#&"'\s<>\\])`

func rutubeURL(base, query string) string {
	values, _ := url.ParseQuery(strings.ReplaceAll(query, "&amp;", "&"))
	if p := values.Get("p"); p != "" {
		return base + "?p=" + url.QueryEscape(p)
	}
	return base
}

// Домен с поддоменами должен начинать адрес, а не встречаться в пути другого сайта.
const domainStart = `(?i)(?:^|[\s"'<>]|(?:^|[\s"'<>(=])(?:https?:)?//)(?:[\w-]+\.)*`

// sourcePatterns — известные встраиваемые плееры страниц-агрегаторов:
// первое совпадение выигрывает, от точных «плеерных» якорей к запасным
var sourcePatterns = []struct {
	re    *regexp.Regexp
	build func(m []string) string
}{
	{
		// VK Видео: параметры embed-плеера video_ext.php в любом порядке
		regexp.MustCompile(domainStart + `vk(?:video)?\.(?:ru|com)/video_ext\.php\?([^"'\s<\\]+)`),
		func(m []string) string {
			query, _, _ := strings.Cut(m[1], "#")
			vals, _ := url.ParseQuery(strings.ReplaceAll(query, "&amp;", "&"))
			return vkSourceURL(vals.Get("oid"), vals.Get("id"))
		},
	},
	{
		regexp.MustCompile(domainStart + `vk(?:video)?\.(?:ru|com)/video(-?\d+)_(\d+)(?:$|[/?#&"'\s<>\\])`),
		func(m []string) string { return vkSourceURL(m[1], m[2]) },
	},
	{
		regexp.MustCompile(domainStart + `rutube\.ru/(?:video|(?:play/)?embed)/([0-9a-z]{32})` + rutubeTail),
		func(m []string) string { return rutubeURL("https://rutube.ru/video/"+m[1]+"/", m[2]) },
	},
	{
		regexp.MustCompile(domainStart + `rutube\.ru/(?:play|video)/embed/([0-9]+)` + rutubeTail),
		func(m []string) string { return rutubeURL("https://rutube.ru/play/embed/"+m[1], m[2]) },
	},
	{
		regexp.MustCompile(domainStart + `(?:dzen\.ru|zen\.yandex\.ru)/video/watch/([A-Za-z0-9_-]+)`),
		func(m []string) string { return "https://dzen.ru/video/watch/" + m[1] },
	},
	{
		regexp.MustCompile(domainStart + `(?:ok|odnoklassniki)\.ru/video(?:embed)?/(\d+(?:-\d+)*)(?:$|[/?#&"'\s<>\\])`),
		func(m []string) string { return "https://ok.ru/video/" + m[1] },
	},
	{
		regexp.MustCompile(domainStart + `(?:youtube\.com/watch\?([^#"'\s<>\\]+)|(?:youtube\.com/(?:embed/|shorts/)|youtu\.be/)([\w-]{11})(?:$|[/?#&"'\s<>\\]))`),
		func(m []string) string {
			id := m[2]
			if m[1] != "" {
				values, _ := url.ParseQuery(strings.ReplaceAll(m[1], "&amp;", "&"))
				id = values.Get("v")
			}
			if !youtubeID.MatchString(id) {
				return ""
			}
			return "https://www.youtube.com/watch?v=" + id
		},
	},
}

// findSourceURL ищет на странице-агрегаторе прямую ссылку на источник видео.
// Сканируются варианты текста страницы: сырой HTML и с раскрытыми HTML-энтити
// и percent-кодировкой (в src iframe вложенная ссылка закодирована).
func findSourceURL(body string) string {
	variants := []string{body}
	if unescaped := html.UnescapeString(body); unescaped != body {
		variants = append(variants, unescaped)
	}
	for _, text := range variants {
		if decoded := nestedSources(text); decoded != "" && !slices.Contains(variants, decoded) {
			variants = append(variants, decoded)
		}
	}

	for i, text := range variants {
		if strings.Contains(text, `\`) {
			text = escapedURLRe.ReplaceAllStringFunc(text, func(quoted string) string {
				var decoded string
				if json.Unmarshal([]byte(`"`+quoted[1:len(quoted)-1]+`"`), &decoded) == nil {
					return quoted[:1] + decoded + quoted[len(quoted)-1:]
				}
				return quoted
			})
			variants[i] = text
		}
		for _, player := range playerRe.FindAllStringSubmatch(text, -1) {
			// В прямой ссылке %26 и %2B могут быть частью значения параметра.
			raw := html.UnescapeString(player[1])
			if src := sourceURL(raw); src != "" {
				return src
			}
			if decoded := nestedSources(raw); decoded != "" {
				if src := sourceURL(decoded); src != "" {
					return src
				}
			}
		}
	}
	for _, text := range variants {
		if src := sourceURL(text); src != "" {
			return src
		}
	}
	return ""
}

func sourceURL(text string) string {
	for _, p := range sourcePatterns {
		for _, m := range p.re.FindAllStringSubmatch(text, -1) {
			if src := p.build(m); src != "" {
				return src
			}
		}
	}
	return ""
}

// Декодируем вложенные адреса отдельно, иначе %26 внутри значения создаст новый параметр.
func nestedSources(s string) string {
	if !strings.Contains(s, "%") {
		return ""
	}
	var b strings.Builder
	for _, match := range encodedSourceRe.FindAllStringSubmatch(s, -1) {
		if decoded, err := url.PathUnescape(match[1]); err == nil {
			b.WriteString(decoded)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Первичная проверка адреса. Повторные соединения внешних программ ограничивает nftables.
func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, prefix := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "168.63.129.16/32", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16",
	} {
		if netip.MustParsePrefix(prefix).Contains(ip) {
			return false
		}
	}
	return true
}

var lookupNetIP = net.DefaultResolver.LookupNetIP

func checkDownloadURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return errors.New("недопустимая ссылка")
	}
	ips, err := lookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return fmt.Errorf("не удалось определить адрес сервера: %w", err)
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return errors.New("загрузка из внутренней сети запрещена")
		}
	}
	return nil
}

// Проверка после DNS действует и при перенаправлениях.
var sourceDialer = net.Dialer{Control: func(_, addr string, _ syscall.RawConn) error {
	dst, err := netip.ParseAddrPort(addr)
	if err != nil || !publicIP(dst.Addr()) {
		return errors.New("недопустимый адрес источника")
	}
	return nil
}}

var sourceClient = &http.Client{Transport: &http.Transport{DialContext: sourceDialer.DialContext}}

// resolveVideoSource заменяет страницы-агрегаторы (Яндекс.Видео) на прямую
// ссылку источника; остальные ссылки не трогает.
func resolveVideoSource(ctx context.Context, pageURL string) string {
	if !yandexVideoRe.MatchString(pageURL) {
		return pageURL
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, pageURL, nil)
	if err != nil {
		log.Printf("[source] некорректная ссылка: url=%s err=%v", pageURL, err)
		return pageURL
	}
	req.Header.Set("User-Agent", ytDlpUserAgent())
	req.Header.Set("Accept-Language", "ru,en;q=0.9")
	resp, err := sourceClient.Do(req)
	if err != nil {
		log.Printf("[source] страница не открылась: url=%s err=%v", pageURL, err)
		return pageURL
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("[source] источник не определён: HTTP %d", resp.StatusCode)
		return pageURL
	}
	const maxPageSize = 2 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageSize+1))
	if err != nil {
		log.Printf("[source] не удалось прочитать страницу: url=%s err=%v", pageURL, err)
		return pageURL
	}
	if len(body) > maxPageSize {
		// обрезаем по последней кавычке, чтобы не поймать половину ссылки на границе
		cut := bytes.LastIndexByte(body[:maxPageSize], '"')
		if cut < 0 {
			cut = maxPageSize - 1
		}
		body = body[:cut+1]
		log.Printf("[source] страница больше %d КБ — читаю начало: url=%s", maxPageSize/1024, pageURL)
	}
	src := findSourceURL(string(body))
	if src == "" {
		log.Printf("[source] источник на странице не найден: url=%s", pageURL)
		return pageURL
	}
	log.Printf("[source] источник: url=%s → %s", pageURL, src)
	return src
}

func downloadVideo(parent context.Context, rawURL string, onProgress progressFunc, allowInstagramLogin bool) (*downloadResult, error) {
	ctx, cancel := context.WithTimeout(parent, downloadTimeout)
	defer cancel()

	if err := checkDownloadURL(ctx, rawURL); err != nil {
		return nil, err
	}

	// страницы-агрегаторы (Яндекс.Видео) заменяем на прямую ссылку источника
	source := resolveVideoSource(ctx, rawURL)
	result, err := downloadVideoFormats(ctx, source, onProgress, "")
	cookiesPath := os.Getenv("INSTAGRAM_COOKIES_FILE")
	var ytErr *ytDlpUserError
	if !allowInstagramLogin || cookiesPath == "" || !errors.As(err, &ytErr) || ctx.Err() != nil {
		return result, err
	}
	retryURL := instagramLoginRetryURL(rawURL, ytErr.msg)
	if retryURL == "" {
		return result, err
	}

	// yt-dlp может перезаписать cookie-файл. Каждой загрузке даём отдельную копию.
	cookies, readErr := os.ReadFile(cookiesPath)
	if readErr != nil {
		log.Printf("[instagram] не удалось прочитать файл сессии: %v", readErr)
		return result, err
	}
	dir, mkErr := os.MkdirTemp("", "tg-session-*")
	if mkErr != nil {
		return nil, fmt.Errorf("не удалось создать директорию для сессии Instagram: %w", mkErr)
	}
	defer removeDownloadDir(dir)
	copyPath := filepath.Join(dir, "cookies.txt")
	if writeErr := os.WriteFile(copyPath, cookies, 0600); writeErr != nil {
		return nil, fmt.Errorf("не удалось подготовить сессию Instagram: %w", writeErr)
	}
	log.Printf("[instagram] повторная попытка с авторизацией: url=%s", retryURL)
	return downloadVideoFormats(ctx, retryURL, onProgress, copyPath)
}

func instagramLoginRetryURL(rawURL, message string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || !instagramPostPath.MatchString(u.EscapedPath()) {
		return ""
	}
	host := strings.ToLower(u.Host)
	if host != "instagram.com" && host != "www.instagram.com" {
		return ""
	}
	message = strings.ToLower(message)
	if !strings.HasPrefix(message, "[instagram] ") {
		return ""
	}
	for _, marker := range []string{
		"empty media response", "login required", "restricted video",
		"the webpage request was redirected to the login page",
		"this content is only available for registered users who follow this account",
	} {
		if strings.Contains(message, marker) {
			return "https://www.instagram.com" + strings.TrimSuffix(u.Path, "/") + "/"
		}
	}
	return ""
}

func readDownloadResult(dir string) (*downloadResult, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0, err
	}
	for _, e := range entries {
		// При обрыве по лимиту yt-dlp может вернуть код 0 и оставить отдельную аудиодорожку.
		if strings.HasSuffix(e.Name(), ".part") || strings.HasSuffix(e.Name(), ".ytdl") {
			return nil, 0, errVideoTooLarge
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "result.json"))
	if err != nil {
		return nil, 0, err
	}
	var vi videoInfo
	if err := json.Unmarshal(data, &vi); err != nil {
		return nil, 0, err
	}
	path := filepath.Clean(vi.FilePath)
	if filepath.Dir(path) != dir || filepath.Base(path) == "result.json" || filepath.Base(path) == "format.txt" {
		return nil, 0, errors.New("неверный путь к видео")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, 0, errors.New("нет готового видеофайла")
	}
	if info.Size() > maxFileSize {
		return nil, info.Size(), errVideoTooLarge
	}
	r := &downloadResult{filePath: path, width: vi.Width, height: vi.Height}
	if vi.Duration > 0 {
		r.duration = time.Duration(vi.Duration * float64(time.Second))
	}
	return r, info.Size(), nil
}

func ytDlpArgs(dir, sortKey string, preferMuxed bool, excluded string) []string {
	// Один ринг лестницы = один запуск yt-dlp. Селектор, по порядку:
	//  1) склейка avc1-видео со звуком через ffmpeg — так качаются ролики
	//     с раздельными потоками (шортсы и большинство YouTube-видео: даже
	//     если у ролика есть готовый muxed-файл, это обычно только 360p);
	//  2) готовый muxed-файл mp4 (Instagram и т.п. — там склейки нет,
	//     остаётся проверенный h264-в-mp4), затем любой muxed-контейнер;
	//  3) последний резерв — склейка потоков любого кодека.
	// Сортировка -S: res:N понижает качество при превышении лимита Telegram
	// (учитывает вертикальные видео — шортсы), codec:avc:m4a предпочитает
	// самый совместимый с Telegram кодек h264+aac.
	const muxed = "best[ext=mp4][filesize<=?50M]/best[filesize<=?50M]"
	const split = "bv[vcodec^=avc1][filesize<=?50M]+ba[filesize<=?50M]"
	const fallback = "bv[filesize<=?50M]+ba[filesize<=?50M]/best/bv+ba"
	outPath := filepath.Join(dir, "%(title).180B.%(ext)s")
	formatSelector := split + "/" + muxed + "/" + fallback
	if preferMuxed {
		// Если размер дорожек неизвестен, в конце даём приоритет готовому файлу.
		formatSelector = muxed + "/" + split + "/" + fallback
	}
	if excluded != "" {
		formatSelector = strings.NewReplacer("bv", "bv"+excluded, "ba", "ba"+excluded, "best", "best"+excluded).Replace(formatSelector)
	}

	return []string{
		"--ignore-config", "--no-playlist", "--playlist-items", "1", "--no-write-playlist-metafiles",
		"-f", formatSelector,
		"-S", sortKey,
		"--merge-output-format", "mp4",
		"--keep-video", // После быстрой склейки нужны размеры обеих исходных дорожек.
		"--max-filesize", "50M",
		"--abort-on-unavailable-fragments",
		"--concurrent-fragments", strconv.Itoa(maxConcurrentFragments),
		"--print-to-file", "after_move:%(.{filepath,duration,width,height})j", filepath.Join(dir, "result.json"),
		"--print-to-file", "before_dl:%(requested_formats.0.format_id,format_id)s\n%(formats.1.format_id|)s\n%(requested_formats.1.format_id|)s", filepath.Join(dir, "format.txt"),
		"-o", outPath,
		"--no-warnings",
		"--newline",
		"--progress-template",
		"PROG:%(progress._percent_str)s|%(progress._downloaded_bytes_str)s|%(progress._total_bytes_str)s|%(progress._speed_str)s",
		"--user-agent", ytDlpUserAgent(),
	}
}

func downloadVideoFormats(ctx context.Context, url string, onProgress progressFunc, cookiesPath string) (*downloadResult, error) {
	sortKeys := []string{
		"res:720,codec:avc:m4a",
		"res:480,codec:avc:m4a",
		"res:360,codec:avc:m4a",
		"res:240,codec:avc:m4a",
		"res:240,codec:avc:m4a", // Готовый файл пробуем отдельно после раздельных дорожек 240p.
	}

	var lastErr error
	var rejected error
	var excluded string
	var retryFilters string
	var dir string
	audioRetried := false
	for i := 0; i < len(sortKeys); i++ {
		sortKey := sortKeys[i]
		if ctx.Err() != nil {
			break
		}
		if dir != "" {
			removeDownloadDir(dir)
		}
		var mkErr error
		dir, mkErr = os.MkdirTemp(downloadDir, "tg-video-*")
		if mkErr != nil {
			return nil, fmt.Errorf("не удалось создать временную директорию: %v", mkErr)
		}
		log.Printf("[yt-dlp] попытка %d/%d: url=%s sort=%s", i+1, len(sortKeys), url, sortKey)

		filters := excluded
		retryingMerge := retryFilters != ""
		if retryingMerge {
			filters, retryFilters = retryFilters, ""
		}
		args := ytDlpArgs(dir, sortKey, i == len(sortKeys)-1, filters)
		if cookiesPath != "" {
			args = append(args, "--cookies", cookiesPath)
		}
		args = append(args, "--", url)

		out, err := runYtDlpDownload(ctx, dir, args, onProgress)
		mergeFailed := errors.Is(err, errInvalidVideo)
		if err == nil {
			r, size, resultErr := readDownloadResult(dir)
			if resultErr == nil {
				resultErr = probeVideo(ctx, r)
			}
			if resultErr == nil {
				// В отдельном каталоге этой попытки оставляем только проверенный файл.
				entries, err := os.ReadDir(dir)
				if err != nil {
					log.Printf("[yt-dlp] не удалось прочитать каталог %s: %v", dir, err)
				}
				for _, entry := range entries {
					if entry.Name() != filepath.Base(r.filePath) && entry.Type().IsRegular() {
						if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
							log.Printf("[yt-dlp] не удалось удалить временный файл %s: %v", entry.Name(), err)
						}
					}
				}
				log.Printf("[yt-dlp] попытка %d успех: url=%s sort=%s file=%s size=%s", i+1, url, sortKey, filepath.Base(r.filePath), formatFileSize(size))
				return r, nil
			}
			err = resultErr
			log.Printf("[yt-dlp] попытка %d: пригодного файла нет (url=%s, err=%v)", i+1, url, resultErr)
			if !errors.Is(err, errInvalidVideo) && !errors.Is(err, errVideoTooLarge) {
				lastErr = err
				break
			}
		} else if !errors.Is(err, errVideoTooLarge) {
			log.Printf("[yt-dlp] попытка %d неудача: url=%s sort=%s err=%v вывод=%q", i+1, url, sortKey, err, truncateStr(strings.TrimSpace(out), 500))
		}
		lastErr = err
		var ytErr *ytDlpUserError
		var msg string
		if errors.As(err, &ytErr) {
			msg = strings.ToLower(ytErr.msg)
			if rejected != nil && strings.Contains(msg, "requested format is not available") {
				lastErr = rejected
				if retryingMerge {
					continue
				}
				break
			}
		}
		// Без выбранной дорожки и альтернатив смена качества бесполезна.
		data, readErr := os.ReadFile(filepath.Join(dir, "format.txt"))
		id, rest, _ := strings.Cut(string(data), "\n")
		second, audio, _ := strings.Cut(rest, "\n")
		if readErr != nil || id == "" || second == "" {
			break
		}
		trackFailed := trackHTTPError.MatchString(msg)
		tooLarge := errors.Is(err, errVideoTooLarge)
		if !trackFailed && !tooLarge && !errors.Is(err, errInvalidVideo) {
			if strings.HasPrefix(msg, "postprocessing:") || retryingMerge {
				continue
			}
			break
		}
		rejected = err
		audio = strings.TrimSpace(audio)
		if audio != "" && (mergeFailed || tooLarge || trackFailed) {
			videoPath, audioFits := splitTracksFit(dir, id, audio)
			videoFits := videoPath != ""
			if videoFits && mergeFailed {
				// Ошибку склейки мог вызвать повреждённый звук.
				if _, lookupErr := exec.LookPath("ffprobe"); lookupErr != nil {
					lastErr = fmt.Errorf("не удалось найти ffprobe: %w", lookupErr)
					break
				}
				probeErr := probeVideo(ctx, &downloadResult{filePath: videoPath})
				if probeErr != nil && !errors.Is(probeErr, errInvalidVideo) {
					lastErr = probeErr
					break
				}
				videoFits = probeErr == nil
				audioFits = false
			}
			if videoFits && !audioFits {
				id = audio
			}
			if videoFits && !audioRetried && formatIDPattern.MatchString(audio) {
				// При превышении после склейки вернём исходный звук на следующем качестве.
				if audioFits {
					retryFilters = excluded + `[format_id!="` + audio + `"]`
				}
				sortKeys = slices.Insert(sortKeys, i+1, sortKey)
				audioRetried = true
			}
		}
		if formatIDPattern.MatchString(id) {
			excluded += `[format_id!="` + id + `"]`
		}
	}

	if dir != "" {
		removeDownloadDir(dir)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, lastErr
}

// yt-dlp оставляет готовую дорожку в файле <название>.f<ID>.<расширение>.
func splitTracksFit(dir, video, audio string) (videoPath string, audioFits bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		name := entry.Name()
		base := strings.TrimSuffix(name, filepath.Ext(name))
		isVideo := strings.HasSuffix(base, ".f"+video)
		if !isVideo && !strings.HasSuffix(base, ".f"+audio) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxFileSize {
			continue
		}
		if isVideo {
			videoPath = filepath.Join(dir, name)
		} else {
			audioFits = true
		}
	}
	return videoPath, audioFits
}

// truncateUTF8 обрезает строку до max байт, не разрывая UTF-8 символ
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return truncateUTF8(s, maxLen) + "…"
}
