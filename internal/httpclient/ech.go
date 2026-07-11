// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// ech.go — HTTP-транспорт с Encrypted Client Hello (ECH). Имя хоста в обычном
// TLS-рукопожатии передаётся открытым текстом (SNI) — DPI-фильтры проблемных
// сетей режут соединение по нему (например, рабочий Wi-Fi душит rutracker.org,
// хотя браузер с ECH проходит). ECH шифрует ClientHello: фильтру не на что
// смотреть. ECH-ключ для домена публикуется в DNS HTTPS-записи (RR type 65);
// получаем его через DNS-over-HTTPS (сам DoH идёт по IP резолвера, не светя
// домен трекера), кладём в tls.Config.EncryptedClientHelloConfigList.
//
// Деградация мягкая: нет ключа / DoH недоступен / ECH отвергнут сервером —
// падаем на обычный TLS, соединение всё равно устанавливается.
package httpclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// dohEndpoints — резолверы DNS-over-HTTPS (по IP, чтобы запрос к ним самим не
// зависел от блокировки доменов). Первый ответивший выигрывает.
var dohEndpoints = []string{
	"https://1.1.1.1/dns-query",
	"https://8.8.8.8/dns-query",
}

// echResolver кеширует ECHConfigList по хосту (TTL фиксированный — ключи
// Cloudflare меняются редко, час более чем достаточно).
type echResolver struct {
	mu    sync.Mutex
	cache map[string]echEntry
	httpc *http.Client
}

type echEntry struct {
	list []byte
	exp  time.Time
}

const echTTL = time.Hour

func newECHResolver() *echResolver {
	return &echResolver{
		cache: map[string]echEntry{},
		// Отдельный клиент для DoH с собственным таймаутом — НЕ ECH (иначе
		// рекурсия), обычный TLS к резолверу по его IP.
		httpc: &http.Client{Timeout: 5 * time.Second},
	}
}

// get возвращает ECHConfigList для хоста (nil, если не нашли — это не ошибка,
// вызывающий просто пойдёт обычным TLS).
func (r *echResolver) get(ctx context.Context, host string) []byte {
	r.mu.Lock()
	if e, ok := r.cache[host]; ok && time.Now().Before(e.exp) {
		r.mu.Unlock()
		return e.list
	}
	r.mu.Unlock()

	list := r.resolve(ctx, host)

	r.mu.Lock()
	r.cache[host] = echEntry{list: list, exp: time.Now().Add(echTTL)}
	r.mu.Unlock()
	return list
}

// resolve запрашивает HTTPS RR (type 65) через DoH и извлекает ECH SvcParam.
func (r *echResolver) resolve(ctx context.Context, host string) []byte {
	query, err := buildDNSQuery(host)
	if err != nil {
		return nil
	}

	for _, endpoint := range dohEndpoints {
		resp := r.queryDoH(ctx, endpoint, query)
		if resp == nil {
			continue
		}
		if ech := extractECH(resp, host); ech != nil {
			return ech
		}
	}
	return nil
}

func (r *echResolver) queryDoH(ctx context.Context, endpoint string, query []byte) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(query))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")

	resp, err := r.httpc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil
	}
	return body
}

// buildDNSQuery собирает DNS-запрос HTTPS RR (type 65) для host в wire-формате.
func buildDNSQuery(host string) ([]byte, error) {
	name, err := dnsmessage.NewName(host + ".")
	if err != nil {
		return nil, err
	}
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  name,
			Type:  dnsmessage.TypeHTTPS,
			Class: dnsmessage.ClassINET,
		}},
	}
	return msg.Pack()
}

// extractECH парсит DoH-ответ, находит HTTPS RR и извлекает ECHConfigList
// (SvcParamKey 5). Возвращает nil, если записи/параметра нет.
func extractECH(respBytes []byte, host string) []byte {
	var p dnsmessage.Parser
	if _, err := p.Start(respBytes); err != nil {
		return nil
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil
	}
	for {
		h, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return nil
		}
		if h.Type != dnsmessage.TypeHTTPS {
			_ = p.SkipAnswer()
			continue
		}
		ur, err := p.UnknownResource()
		if err != nil {
			return nil
		}
		if ech := parseSVCBForECH(ur.Data); ech != nil {
			return ech
		}
	}
	return nil
}

// parseSVCBForECH парсит RDATA HTTPS/SVCB записи и достаёт значение SvcParam
// key=5 (ech) — это и есть готовый ECHConfigList для tls.Config.
//
// RDATA: SvcPriority(2) | TargetName(domain) | {SvcParamKey(2) SvcParamLen(2) Value}*
func parseSVCBForECH(rdata []byte) []byte {
	const svcParamKeyECH = 5

	if len(rdata) < 2 {
		return nil
	}
	off := 2 // пропускаем SvcPriority

	// TargetName — последовательность меток len|bytes до нулевого октета.
	for off < len(rdata) {
		l := int(rdata[off])
		off++
		if l == 0 {
			break
		}
		off += l
	}
	if off > len(rdata) {
		return nil
	}

	for off+4 <= len(rdata) {
		key := int(rdata[off])<<8 | int(rdata[off+1])
		ln := int(rdata[off+2])<<8 | int(rdata[off+3])
		off += 4
		if off+ln > len(rdata) {
			return nil
		}
		if key == svcParamKeyECH {
			out := make([]byte, ln)
			copy(out, rdata[off:off+ln])
			return out
		}
		off += ln
	}
	return nil
}

var sharedECHResolver = newECHResolver()

// connectHandshakeTimeout ограничивает ФАЗУ подключения+TLS-рукопожатия — отдельно
// от (более длинного) бюджета на ЧТЕНИЕ ответа. На сети с DPI-блоком (RuTracker из
// Польши) TLS ClientHello молча дропается → рукопожатие ВИСИТ; без этого предела
// оно держало бы весь per-source бюджет (30с). Так заблокированный трекер
// отваливается за ~8с (нет смысла ждать), а достучавшийся (ECH пробил ИЛИ не
// блокируют) рукопожатие проходит за <1с — и дальше чтение ответа идёт на ПОЛНОМ
// контексте вызывающего (медленный, но живой трекер дожидается). Ровно «фазовый
// отброс»: быстро при блоке, ждём при медленном ответе.
const connectHandshakeTimeout = 8 * time.Second

// echDialTLSContext устанавливает TLS-соединение с ECH, если для хоста удалось
// получить ключ; иначе — обычный TLS. Подключается как Transport.DialTLSContext.
func echDialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	// Жёсткий дедлайн только на connect+handshake (см. connectHandshakeTimeout).
	// Производный от ctx → отмена запроса по-прежнему прерывает рукопожатие раньше.
	dialCtx, cancel := context.WithTimeout(ctx, connectHandshakeTimeout)
	defer cancel()

	dialer := &net.Dialer{Timeout: connectHandshakeTimeout}
	rawConn, err := dialer.DialContext(dialCtx, network, addr)
	if err != nil {
		return nil, err
	}

	cfg := &tls.Config{ServerName: host}
	if list := sharedECHResolver.get(dialCtx, host); len(list) > 0 {
		cfg.EncryptedClientHelloConfigList = list
	}

	tlsConn := tls.Client(rawConn, cfg)
	if err := tlsConn.HandshakeContext(dialCtx); err != nil {
		_ = rawConn.Close()
		// ECH мог быть отвергнут (устаревший ключ и т.п.) — один повтор
		// обычным TLS, чтобы не терять работоспособность из-за ECH.
		if cfg.EncryptedClientHelloConfigList != nil {
			rawConn2, derr := dialer.DialContext(dialCtx, network, addr)
			if derr != nil {
				return nil, derr
			}
			plain := tls.Client(rawConn2, &tls.Config{ServerName: host})
			if herr := plain.HandshakeContext(dialCtx); herr != nil {
				_ = rawConn2.Close()
				return nil, herr
			}
			_ = plain.SetDeadline(time.Time{}) // снять дедлайн рукопожатия с conn
			return plain, nil
		}
		return nil, err
	}
	_ = tlsConn.SetDeadline(time.Time{}) // снять дедлайн рукопожатия → чтение без него
	return tlsConn, nil
}

var (
	sharedECHTransport *http.Transport
	echTransportOnce   sync.Once
)

// NewECHTransport returns a shared http.Transport that encrypts the TLS SNI via
// ECH where the destination publishes an ECH key, falling back to plain TLS.
// One instance is reused across callers so the connection pool and ECH-key
// cache are shared (per-search trackers reconnect rarely).
func NewECHTransport() *http.Transport {
	echTransportOnce.Do(func() {
		sharedECHTransport = &http.Transport{
			DialTLSContext:    echDialTLSContext,
			ForceAttemptHTTP2: false,
			MaxIdleConns:      50,
			IdleConnTimeout:   90 * time.Second,
			// connect+handshake bounded in echDialTLSContext (connectHandshakeTimeout).
			TLSHandshakeTimeout: 15 * time.Second,
			// Ответ обязан НАЧАТЬСЯ (прийти заголовки) за этот срок — отдельно от чтения
			// тела. RuTracker за Cloudflare с мёртвым origin: соединение встаёт, но
			// заголовки НЕ идут (CF ждёт origin) → без этого виснет весь per-source
			// бюджет (30с). Живой трекер шлёт заголовки за <2с; тело потом читается на
			// полном контексте (медленный, но живой — дожидается). «Фазовый отброс».
			ResponseHeaderTimeout: 12 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
	})
	return sharedECHTransport
}
