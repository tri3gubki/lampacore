// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	loginForm   = "form"
	loginPost   = "post"
	loginCookie = "cookie"

	// maxBodyBytes caps how much HTML we read from any single response.
	maxBodyBytes = 16 << 20 // 16 MiB

	userAgent = "PalinkaCore/1.0 (+cardigann)"

	// loginVerifyTTL — как долго доверять подтверждённой сессии БЕЗ повторного
	// login.test. RuTracker троттлит ФОРУМ (rutracker.org) при всплеске запросов;
	// раньше КАЖДЫЙ поиск делал 2 форум-запроса: login.test (forum/index.php) +
	// сам поиск (forum/tracker.php). Резолв hash'ей уже ушёл на отдельный API-хост
	// (не троттлит), но test удваивал нагрузку на форум на ровном месте — кука
	// живёт ~10 лет, проверять её каждый поиск незачем. В пределах TTL test
	// пропускается → на поиск остаётся 1 форум-запрос (вдвое меньше троттла).
	// Истёкшую куку обнаружим после TTL (или по пустой выдаче) — приемлемо.
	loginVerifyTTL = 15 * time.Minute
)

// session wraps an http.Client with a cookie jar plus the login state machine.
// It is safe for concurrent use: callers go through ensureLoggedIn / get.
type session struct {
	def    *Definition
	config map[string]string
	base   string

	mu           sync.Mutex
	client       *http.Client
	loggedIn     bool
	cookieSeed   bool      // for cookie-method: whether the configured cookie was seeded
	lastVerified time.Time // when login.test last confirmed the session (TTL skip)
}

// newSession builds a session. When client is nil a fresh client with a cookie
// jar is created; an injected client is wrapped with a jar if it lacks one.
func newSession(def *Definition, config map[string]string, client *http.Client) (*session, error) {
	base := def.BaseURL(config)
	if base == "" {
		return nil, fmt.Errorf("cardigann: %s has no base URL", def.ID)
	}
	if client == nil {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, err
		}
		client = &http.Client{Jar: jar}
	} else if client.Jar == nil {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, err
		}
		// Copy so we don't mutate a caller-shared client's jar field surprisingly.
		c := *client
		c.Jar = jar
		client = &c
	}
	return &session{def: def, config: config, base: strings.TrimRight(base, "/"), client: client}, nil
}

// resolve joins a definition-relative path onto the base URL.
func (s *session) resolve(path string) (string, error) {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path, nil
	}
	u, err := url.Parse(s.base)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	return u.ResolveReference(ref).String(), nil
}

// ensureLoggedIn logs in if needed. If a session already exists it first runs
// the login test; on failure (or when no session yet) it re-authenticates.
func (s *session) ensureLoggedIn(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.def.Login == nil {
		return nil // public tracker
	}

	if s.loggedIn {
		// В пределах TTL доверяем сессии без повторного login.test — не бьём по
		// форуму лишний раз (главный источник троттла RuTracker, см. loginVerifyTTL).
		if time.Since(s.lastVerified) < loginVerifyTTL {
			return nil
		}
		alive, err := s.testSession(ctx)
		if err == nil && alive {
			s.lastVerified = time.Now()
			return nil
		}
		s.loggedIn = false // fall through to re-login
	}

	if err := s.doLogin(ctx); err != nil {
		return err
	}
	s.loggedIn = true
	s.lastVerified = time.Now()
	return nil
}

// testSession runs login.test (if defined) to check the session is still alive.
// With no test configured we optimistically assume it is.
func (s *session) testSession(ctx context.Context) (bool, error) {
	test := s.def.Login.Test
	if test == nil || test.Path == "" {
		return true, nil
	}
	u, err := s.resolve(test.Path)
	if err != nil {
		return false, err
	}
	body, status, err := s.rawGet(ctx, u)
	if err != nil {
		return false, err
	}
	if status < 200 || status >= 300 {
		return false, nil
	}
	if test.Selector == "" {
		return true, nil
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return false, err
	}
	return newDocument(doc).Find(test.Selector).Length() > 0, nil
}

// doLogin performs the configured login method.
func (s *session) doLogin(ctx context.Context) error {
	login := s.def.Login
	ctxData := templateContext{Config: s.config}

	switch login.Method {
	case loginCookie:
		return s.seedCookie()
	case loginForm, loginPost:
		inputs, err := renderInputs(login.Inputs, ctxData)
		if err != nil {
			return err
		}
		// Логин-форма живёт в той же кодировке, что и поиск (Кинозал —
		// cp1251): кириллический ник в UTF-8 сервер не узнаёт — отказ при
		// верном пароле (AUDIT-2026-07-09 P5).
		if enc := s.def.Search.Encoding; enc != "" {
			for k, v := range inputs {
				inputs[k] = transcodeQuery(v, enc)
			}
		}
		loginURL, err := s.resolve(login.Path)
		if err != nil {
			return err
		}
		if login.Method == loginForm {
			// Prime cookies / CSRF by fetching the login page first.
			if _, _, err := s.rawGet(ctx, loginURL); err != nil {
				return fmt.Errorf("cardigann: GET login page: %w", err)
			}
		}
		body, status, err := s.postForm(ctx, loginURL, inputs)
		if err != nil {
			return err
		}
		return s.checkLoginResult(body, status)
	default:
		return fmt.Errorf("cardigann: unsupported login method %q", login.Method)
	}
}

// seedCookie installs the cookie supplied via config (key "cookie") into the
// jar for the base host. Used by the "cookie" login method.
func (s *session) seedCookie() error {
	raw := strings.TrimSpace(s.config["cookie"])
	if raw == "" {
		return fmt.Errorf("cardigann: login method cookie requires a 'cookie' config value")
	}
	u, err := url.Parse(s.base)
	if err != nil {
		return err
	}
	var cookies []*http.Cookie
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		cookies = append(cookies, &http.Cookie{
			Name:  strings.TrimSpace(kv[0]),
			Value: strings.TrimSpace(kv[1]),
		})
	}
	if len(cookies) == 0 {
		return fmt.Errorf("cardigann: empty cookie config")
	}
	s.client.Jar.SetCookies(u, cookies)
	s.cookieSeed = true
	return nil
}

// checkLoginResult inspects the login response for a configured error signal.
func (s *session) checkLoginResult(body []byte, status int) error {
	if status >= 400 {
		return fmt.Errorf("cardigann: login returned status %d", status)
	}
	errCfg := s.def.Login.Error
	if errCfg == nil {
		return nil
	}
	text := string(body)
	if errCfg.Message != "" && strings.Contains(text, errCfg.Message) {
		return fmt.Errorf("cardigann: login failed: %s", errCfg.Message)
	}
	if errCfg.Selector != "" {
		doc, err := html.Parse(strings.NewReader(text))
		if err == nil && newDocument(doc).Find(errCfg.Selector).Length() > 0 {
			return fmt.Errorf("cardigann: login failed (error selector matched)")
		}
	}
	return nil
}

// get fetches a URL through the (already authenticated) session and returns the
// parsed document root.
func (s *session) get(ctx context.Context, rawURL string) (*html.Node, error) {
	body, status, err := s.rawGet(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("cardigann: request %s returned status %d", rawURL, status)
	}
	return html.Parse(strings.NewReader(string(body)))
}

// getRetry повторяет get при ошибке. У RuTracker за Cloudflare отказы ПОШТУЧНЫЕ:
// ECH-рукопожатие (обходит SNI-блок провайдера) и сам origin (.org 521) флапают
// от запроса к запросу — повтор часто проходит. До attempts попыток с коротким
// нарастающим backoff; прекращаем, если контекста почти не осталось (per-source
// бюджет ~30с) или он отменён. Так один EOF/521 больше не = «rutracker пусто».
func (s *session) getRetry(ctx context.Context, rawURL string, attempts int) (*html.Node, error) {
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			back := time.Duration(400*i) * time.Millisecond // 0.4с, 0.8с, …
			if dl, ok := ctx.Deadline(); ok && time.Until(dl) < back+4*time.Second {
				break // ещё одна попытка не влезет в бюджет — не начинаем
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(back):
			}
		}
		doc, err := s.get(ctx, rawURL)
		if err == nil {
			return doc, nil
		}
		lastErr = err
		// «Ответ так и не начался» (connect/handshake-лимит ИЛИ ResponseHeaderTimeout
		// ИЛИ i/o-таймаут) = трекер сейчас НЕ отвечает (блок/мёртвый origin, а не
		// «моргнул»). Повтор в том же окне бесполезен и сожрёт бюджет → выходим сразу,
		// выдачу закроет mytracker. Ретраим ТОЛЬКО не-таймаут (reset/неожиданный EOF — флап,
		// где свежая попытка реально может пройти).
		if isNoResponseTimeout(err) {
			break
		}
		if ctx.Err() != nil {
			break // контекст истёк/отменён — дальше бессмысленно
		}
	}
	return nil, lastErr
}

// isNoResponseTimeout сообщает, что запрос упал по ТАЙМАУТУ «ответ не начался»:
// внутренний дедлайн connect/handshake (context.DeadlineExceeded из dialCtx),
// ResponseHeaderTimeout или сетевой i/o-таймаут. Такие повторять в том же окне
// бессмысленно (см. getRetry).
func isNoResponseTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

func (s *session) rawGet(ctx context.Context, rawURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	return s.do(req)
}

// rawGetBytes fetches a URL through the authenticated session and returns the
// RAW body bytes WITHOUT charset decoding — for BINARY payloads like .torrent
// files (do()'s charset→UTF-8 reader would corrupt them). Used by
// DownloadTorrent (Fix C).
func (s *session) rawGetBytes(ctx context.Context, rawURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("cardigann: request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("cardigann: read body: %w", err)
	}
	return body, resp.StatusCode, nil
}

func (s *session) postForm(ctx context.Context, rawURL string, inputs map[string]string) ([]byte, int, error) {
	form := url.Values{}
	for k, v := range inputs {
		form.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)
	return s.do(req)
}

func (s *session) do(req *http.Request) ([]byte, int, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("cardigann: request failed: %w", err)
	}
	defer resp.Body.Close()
	// LimitReader сам молча режет на cap'е — hash-resolver страница > 16 MB
	// раньше теряла tail без какого-либо сигнала. Counting-wrapper позволяет
	// заметить факт усечения и залогировать warn (не error — иногда tail
	// действительно не нужен).
	cr := &countingReader{r: io.LimitReader(resp.Body, maxBodyBytes), cap: maxBodyBytes}
	// Decode the response into UTF-8 from its declared charset (Content-Type or
	// <meta>). Russian trackers like Kinozal serve windows-1251 — without this
	// Cyrillic titles come back as garbage.
	reader, err := charset.NewReader(cr, resp.Header.Get("Content-Type"))
	if err != nil {
		reader = cr // fall back to raw bytes
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("cardigann: read body: %w", err)
	}
	if cr.read >= cr.cap {
		// На cap'е LimitReader возвращает EOF — мы не можем отличить
		// «ровно cap байт» от «был cut». Если попало на границу — warn,
		// в худшем случае пользователь увидит fewer rows / битый magnet.
		slog.Warn("cardigann: response body hit size cap, may be truncated",
			"url", req.URL.String(),
			"cap_bytes", cr.cap)
	}
	return body, resp.StatusCode, nil
}

// countingReader считает прочитанные байты без всего io.Reader-зоопарка.
type countingReader struct {
	r    io.Reader
	cap  int64
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}
