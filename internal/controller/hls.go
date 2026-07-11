// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Серверная склейка ВНЕШНИХ озвучек в HLS.
//
// Аниме-раздачи часто кладут русскую озвучку ОТДЕЛЬНЫМИ файлами рядом с видео
// (напр. `…/RUS Sound/Crunchyroll/<та же серия>.mka`), а видео несёт лишь
// оригинальную (японскую) дорожку. Внешний плеер, получая один видеофайл, рус-
// дорожку не видит. Здесь мы собираем для серии единый HLS-поток «видео + рус-
// дорожка(и)» через `ffmpeg -c copy` (БЕЗ перекодирования) и отдаём статикой:
// master-плейлист с раздельными аудио-лентами → плеер сам даёт выбор дорожки
// (как у обычного multi-audio файла), перемотка работает (готовые fMP4-сегменты
// на диске + карта в плейлисте).
//
// ДОГОНЯЮЩИЙ режим («Смотреть» во время докачки): видео ffmpeg читает из STDIN,
// куда мы льём догоняющий torrent-reader (качает по мере чтения), а крошечные
// внешние аудио-дорожки сперва докачиваем во временные файлы. event-плейлист
// растёт по мере нарезки; когда видео дочитано — ffmpeg ставит ENDLIST (полная
// перемотка). Для уже скачанного файла reader читает с диска быстро → то же самое.
package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
)

// Аудио-расширения внешних дорожек (рус. дубляж отдельными файлами).
var externalAudioExts = map[string]bool{
	".mka": true, ".aac": true, ".ac3": true, ".eac3": true, ".dts": true,
	".flac": true, ".mp3": true, ".m4a": true, ".opus": true, ".wav": true,
}

func fileStem(p string) string {
	b := filepath.Base(p)
	return strings.TrimSuffix(b, filepath.Ext(b))
}

// matchExternalAudio находит внешние аудио-файлы той же серии, что и videoPath:
// аудио-файл с тем же «стеблем» имени (basename без расширения), что у видео —
// именно так раздачи и упаковывают дорожку (одинаковое имя, разные папки/ext).
// Возвращает относительные пути (как в раздаче), детерминированно отсортированные.
func matchExternalAudio(videoPath string, allPaths []string) []string {
	want := strings.ToLower(fileStem(videoPath))
	var out []string
	for _, p := range allPaths {
		if p == videoPath {
			continue
		}
		if !externalAudioExts[strings.ToLower(filepath.Ext(p))] {
			continue
		}
		if strings.ToLower(fileStem(p)) == want {
			out = append(out, p)
		}
	}
	// Стабильный порядок (по пути) — чтобы индексы дорожек не «прыгали» между
	// запросами одной и той же серии.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// ===== Сессии HLS-склейки =====

type hlsSession struct {
	dir    string
	ready  chan struct{}
	err    error
	cancel context.CancelFunc
	mu     sync.Mutex
	last   time.Time
	// release — счётчик активных стримов (S5/S6): пока сессия жива, торрент
	// не выгружается janitor'ом и не вытесняется eviction'ом. Идемпотентен.
	release func()
}

// hlsReleaseStream снимает счётчик активного стрима сессии (под s.mu).
func hlsReleaseStream(s *hlsSession) {
	s.mu.Lock()
	rel := s.release
	s.release = nil
	s.mu.Unlock()
	if rel != nil {
		rel()
	}
}

var (
	hlsSessions   sync.Map // key "ih:index" -> *hlsSession
	hlsReaperOnce sync.Once
)

func (c *Controller) registerHLSRoutes(r chi.Router) {
	r.Get("/hls/{hash}/{index}/*", c.hlsServe)
	hlsReaperOnce.Do(func() {
		// Осиротевшие каталоги склейки прошлого запуска (крэш/SIGKILL) — им
		// уже никто не сервит, живая сессия свой каталог создаст заново.
		if old, err := filepath.Glob(filepath.Join(os.TempDir(), "lchls-*")); err == nil {
			for _, d := range old {
				_ = os.RemoveAll(d)
			}
		}
		go hlsReaper()
	})
}

// hlsReaper убирает простаивающие сессии (gc temp-dir + kill ffmpeg) — чтобы
// склеенные сегменты и процессы не копились после просмотра.
func hlsReaper() {
	const ttl = 30 * time.Minute
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for range t.C {
		hlsSessions.Range(func(k, v any) bool {
			s := v.(*hlsSession)
			s.mu.Lock()
			idle := time.Since(s.last)
			s.mu.Unlock()
			if idle > ttl {
				hlsSessions.Delete(k)
				hlsReleaseStream(s)
				if s.cancel != nil {
					s.cancel()
				}
				if s.dir != "" {
					_ = os.RemoveAll(s.dir)
				}
			}
			return true
		})
	}
}

func (c *Controller) hlsServe(w http.ResponseWriter, r *http.Request) {
	hashStr := chi.URLParam(r, "hash")
	indexStr := chi.URLParam(r, "index")
	rest := chi.URLParam(r, "*")

	var ih metainfo.Hash
	if err := ih.FromHexString(hashStr); err != nil {
		api.HTTPError(w, "bad hash", http.StatusBadRequest)
		return
	}
	var index int
	if _, err := fmt.Sscanf(indexStr, "%d", &index); err != nil {
		api.HTTPError(w, "bad index", http.StatusBadRequest)
		return
	}

	s := c.hlsEnsureSession(ih, index)
	// Дождаться готовности master-плейлиста (ffmpeg нарезал первый сегмент).
	select {
	case <-s.ready:
	case <-r.Context().Done():
		return
	case <-time.After(90 * time.Second):
		api.HTTPError(w, "hls build timeout", http.StatusGatewayTimeout)
		return
	}
	if s.err != nil {
		// Терминальная ошибка билда: сессию НЕ держим до 30-мин reaper'а —
		// иначе одна неудача (холодная раздача, gotinfo-таймаут, недокачанная
		// .mka) блокировала серию «нет озвучки» на полчаса. Сносим сразу —
		// следующий запрос плеера начнёт склейку заново.
		hlsDropSession(ih, index, s)
		api.HTTPError(w, s.err.Error(), http.StatusServiceUnavailable)
		return
	}
	s.mu.Lock()
	s.last = time.Now()
	s.mu.Unlock()

	// Имя файла из сессии (master.m3u8 / out_*.m3u8 / *.m4s / init_*.mp4).
	// filepath.Base отсекает любые попытки выйти из каталога сессии.
	name := filepath.Base(rest)
	if name == "" || name == "." || name == "/" {
		name = "master.m3u8"
	}
	http.ServeFile(w, r, filepath.Join(s.dir, name))
}

// hlsDropSession убирает ИМЕННО ЭТУ ошибочную сессию (CompareAndDelete — свежую
// сессию ретрая, успевшую занять ключ, не трогаем) и её артефакты.
func hlsDropSession(ih metainfo.Hash, index int, s *hlsSession) {
	key := ih.HexString() + ":" + fmt.Sprint(index)
	hlsSessions.CompareAndDelete(key, s)
	hlsReleaseStream(s)
	if s.cancel != nil {
		s.cancel()
	}
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

// hlsEnsureSession создаёт (или переиспользует) сессию склейки для серии.
func (c *Controller) hlsEnsureSession(ih metainfo.Hash, index int) *hlsSession {
	key := ih.HexString() + ":" + fmt.Sprint(index)
	s := &hlsSession{ready: make(chan struct{}), last: time.Now()}
	actual, loaded := hlsSessions.LoadOrStore(key, s)
	if loaded {
		return actual.(*hlsSession)
	}
	go c.hlsBuild(ih, index, s)
	return s
}

// copyTorrentFile докачивает (читая reader → принудительная загрузка) файл
// раздачи во временный файл. Для крошечных внешних аудио-дорожек это быстро и
// даёт ffmpeg обычный seekable-вход.
func copyTorrentFile(ctx context.Context, f *torrent.File, dst string) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	r := f.NewReader()
	r.SetReadahead(4 << 20)
	defer r.Close()
	done := make(chan error, 1)
	go func() { _, e := io.Copy(out, r); done <- e }()
	select {
	case e := <-done:
		return e
	case <-ctx.Done():
		_ = r.Close()
		return ctx.Err()
	}
}

func (c *Controller) hlsBuild(ih metainfo.Hash, index int, s *hlsSession) {
	var once sync.Once
	ready := func(err error) { once.Do(func() { s.err = err; close(s.ready) }) }

	to, err := c.addTorrentByHash(ih)
	if err != nil {
		ready(fmt.Errorf("torrent: %w", err))
		return
	}
	// Сессия (ffmpeg читает торрент до конца склейки) = живой стрим: защищаем
	// от janitor/eviction; снимет reaper или hlsDropSession (hlsReleaseStream).
	s.mu.Lock()
	s.release = c.incActiveStream(ih)
	s.mu.Unlock()
	select {
	case <-to.GotInfo():
	case <-time.After(gotInfoTimeout):
		ready(fmt.Errorf("gotinfo timeout"))
		return
	}

	files := to.Files()
	if index < 0 || index >= len(files) {
		ready(fmt.Errorf("file index out of range"))
		return
	}
	video := files[index]

	allPaths := make([]string, len(files))
	byPath := make(map[string]*torrent.File, len(files))
	for i, f := range files {
		allPaths[i] = f.Path()
		byPath[f.Path()] = f
	}
	audioPaths := matchExternalAudio(video.Path(), allPaths)
	if len(audioPaths) == 0 {
		ready(fmt.Errorf("no external audio for this file"))
		return
	}

	dir, err := os.MkdirTemp("", "lchls-")
	if err != nil {
		ready(fmt.Errorf("tempdir: %w", err))
		return
	}
	s.dir = dir

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel

	// Будим торрент и делаем видео головой догоняющей загрузки (как /stream).
	c.resumeForStreaming(ih, to, video)

	// Внешние аудио — крошечные: докачиваем целиком во временные файлы (ffmpeg
	// читает их как обычные seekable-входы; пропускаем те, что не докачались).
	var audioTmp []string
	for i, ap := range audioPaths {
		af := byPath[ap]
		if af == nil {
			continue
		}
		actx, acancel := context.WithTimeout(ctx, 60*time.Second)
		tmp := filepath.Join(dir, fmt.Sprintf("aud%d%s", i, filepath.Ext(ap)))
		e := copyTorrentFile(actx, af, tmp)
		acancel()
		if e == nil {
			audioTmp = append(audioTmp, tmp)
		}
	}
	if len(audioTmp) == 0 {
		cancel()
		_ = os.RemoveAll(dir)
		s.dir = ""
		ready(fmt.Errorf("external audio download failed"))
		return
	}

	// ffmpeg: видео из stdin (догоняющий reader), аудио с диска → event-HLS,
	// -c copy (без перекодирования). var_stream_map зеркалит проверенную PoC.
	args := []string{"-v", "error", "-i", "pipe:0"}
	for _, ad := range audioTmp {
		args = append(args, "-i", ad)
	}
	args = append(args, "-map", "0:v:0", "-map", "0:a:0")
	vsm := "v:0,agroup:aud a:0,agroup:aud,language:jpn,default:yes"
	for i := range audioTmp {
		args = append(args, "-map", fmt.Sprintf("%d:a:0", i+1))
		vsm += fmt.Sprintf(" a:%d,agroup:aud,language:rus", i+1)
	}
	args = append(args,
		"-c", "copy",
		"-f", "hls",
		"-hls_segment_type", "fmp4",
		"-hls_playlist_type", "event",
		"-hls_time", "6",
		"-hls_flags", "independent_segments",
		"-var_stream_map", vsm,
		"-master_pl_name", "ff_master.m3u8", // мастер ffmpeg в event-режиме без видео-варианта — пишем свой
		filepath.Join(dir, "out_%v.m3u8"),
	)

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	vr := video.NewReader()
	vr.SetReadahead(fileStorageReadahead)
	cmd.Stdin = vr
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = vr.Close()
		cancel()
		_ = os.RemoveAll(dir)
		s.dir = ""
		ready(fmt.Errorf("ffmpeg start: %w", err))
		return
	}

	// Фоном ждём завершения ffmpeg (видео дочитано или сессию прибили) + чистим.
	go func() {
		werr := cmd.Wait()
		_ = vr.Close()
		// Ошибка до готовности → сообщим запросу; после готовности — это норм
		// завершение (ENDLIST уже записан) либо отмена сессии.
		if werr != nil {
			ready(fmt.Errorf("ffmpeg: %w: %s", werr, strings.TrimSpace(stderr.String())))
		}
	}()

	// Ждём появления видео- и яп-аудио-плейлистов (первый сегмент нарезан), затем
	// пишем СВОЙ master (ffmpeg в event-режиме мастер без видео-варианта) → ready.
	vpl := filepath.Join(dir, "out_0.m3u8") // видео
	apl := filepath.Join(dir, "out_1.m3u8") // встроенная (яп) дорожка
	deadline := time.After(90 * time.Second)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if fileExists(vpl) && fileExists(apl) {
			if err := writeMaster(filepath.Join(dir, "master.m3u8"), len(audioTmp)); err != nil {
				ready(fmt.Errorf("master: %w", err))
				return
			}
			ready(nil)
			return
		}
		select {
		case <-deadline:
			ready(fmt.Errorf("hls build timeout"))
			return
		case <-ctx.Done():
			ready(fmt.Errorf("hls cancelled"))
			return
		case <-tick.C:
		}
	}
}

// writeMaster пишет master-плейлист сами: видео-вариант (out_0) + аудио-ленты
// (out_1 = встроенная яп., out_2..N+1 = внешние рус.). Свой — потому что ffmpeg в
// event-режиме мастер пишет без видео-варианта. Рус-дубляж — дорожка по умолчанию
// (зритель выбрал ext-раздачу именно ради дубляжа).
func writeMaster(path string, rusCount int) error {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	b.WriteString(`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Японский",LANGUAGE="jpn",AUTOSELECT=YES,DEFAULT=NO,URI="out_1.m3u8"` + "\n")
	for i := 0; i < rusCount; i++ {
		def := "NO"
		if i == 0 {
			def = "YES"
		}
		name := "Русский"
		if rusCount > 1 {
			name = fmt.Sprintf("Русский %d", i+1)
		}
		b.WriteString(fmt.Sprintf(`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME=%q,LANGUAGE="rus",AUTOSELECT=YES,DEFAULT=%s,URI="out_%d.m3u8"`+"\n", name, def, i+2))
	}
	b.WriteString(`#EXT-X-STREAM-INF:BANDWIDTH=8000000,AUDIO="aud"` + "\n")
	b.WriteString("out_0.m3u8\n")
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}
