// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// verify.go — кнопки «Проверить» в настройках Palinka: тестовый запрос к
// внешнему сервису с текущими данными (введённое в UI приоритетнее env — см.
// apikeys.go / buildCardigannProvider) и человекочитаемый ответ для Noty.
// Различаем «не задано», «отвергнуто сервисом» и «сервис недоступен».
// Маршрут регистрирует сгенерированный OpenAPI-сервер (запрос валидируется).
//
//	GET /api/v1/verify?what=kinozal|omdb|trakt → {"ok":bool,"message":"…"}
package controller

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/indexers"
	"github.com/tri3gubki/palinkacore/internal/metadata/omdb"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

type verifyResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func (c *Controller) verifyExternal(w http.ResponseWriter, r *http.Request) {
	// Кинозал с логином может отвечать долго; фронт ждёт до 30с.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	var res verifyResult
	switch r.URL.Query().Get("what") {
	case "omdb":
		res = c.verifyOMDb(ctx)
	case "trakt":
		res = c.verifyTrakt(ctx)
	case "kinozal":
		res = c.verifyKinozal(ctx)
	default:
		http.Error(w, "unknown verify target", http.StatusBadRequest)
		return
	}
	writeJSON(w, res)
}

func (c *Controller) verifyOMDb(ctx context.Context) verifyResult {
	key := c.omdbAPIKey()
	if key == "" {
		return verifyResult{false, "Ключ OMDb не задан"}
	}
	ok, reason := omdb.VerifyKey(ctx, key)
	switch {
	case ok:
		return verifyResult{true, "Ключ OMDb работает — рейтинги будут показываться"}
	case reason == "invalid_key":
		return verifyResult{false, "OMDb отверг ключ — проверьте, что он скопирован целиком"}
	case reason == "network":
		return verifyResult{false, "OMDb недоступен — проверьте интернет на сервере"}
	default:
		return verifyResult{false, "OMDb: " + reason}
	}
}

func (c *Controller) verifyTrakt(ctx context.Context) verifyResult {
	id := c.traktClientID()
	if id == "" {
		return verifyResult{false, "Trakt Client ID не задан"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, traktBase+"/movies/trending?limit=1", nil)
	if err != nil {
		return verifyResult{false, "Trakt недоступен — проверьте интернет на сервере"}
	}
	req.Header.Set("trakt-api-key", id)
	req.Header.Set("trakt-api-version", "2")
	resp, err := traktHTTP.Do(req)
	if err != nil {
		return verifyResult{false, "Trakt недоступен — проверьте интернет на сервере"}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		return verifyResult{true, "Trakt работает — подборки на Главной станут точнее"}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return verifyResult{false, "Trakt отверг Client ID — проверьте, что скопирован именно Client ID приложения"}
	default:
		return verifyResult{false, fmt.Sprintf("Trakt ответил кодом %d", resp.StatusCode)}
	}
}

func (c *Controller) verifyKinozal(ctx context.Context) verifyResult {
	c.mu.RLock()
	settings := c.settings
	c.mu.RUnlock()

	var src *api.SearchSource
	if settings != nil && settings.SearchSources != nil {
		for i, s := range *settings.SearchSources {
			if s.ID == "kinozal" {
				src = &(*settings.SearchSources)[i]
				break
			}
		}
	}

	// Кредов нет ни в настройках, ни в env-фолбэке — сразу говорим, чего не
	// хватает, не гоняя заведомо пустой логин.
	hasCreds := src != nil && utils.Val(src.Username) != "" && utils.Val(src.Password) != ""
	hasEnv := os.Getenv("PALINKACORE_CARDIGANN_KINOZAL_USERNAME") != "" &&
		os.Getenv("PALINKACORE_CARDIGANN_KINOZAL_PASSWORD") != ""
	if !hasCreds && !hasEnv {
		return verifyResult{false, "Логин и пароль Кинозала не заданы"}
	}

	probe := api.SearchSource{ID: "kinozal", Type: api.Cardigann}
	if src != nil {
		probe = *src
	}
	// Нарочно МИМО providerCache: verify обязан прогнать настоящий логин с
	// только что введёнными кредами, а не переиспользовать живую сессию.
	p := c.buildCardigannProvider(probe, c.sourceCreds(probe))
	if p == nil {
		return verifyResult{false, "Кинозал: не загрузилось определение трекера"}
	}

	// Пробный поиск по популярному слову: логин-флоу выполнится по-настоящему.
	// Query строим ровно как боевой путь (search.go): только Text, без Type —
	// лишний Type меняет режим поиска определения и даёт пустую выдачу.
	results, err := p.Search(ctx, indexers.Query{Text: "матрица"})
	if err != nil {
		msg := err.Error()
		if len(msg) > 120 {
			msg = msg[:120] + "…"
		}
		if strings.Contains(strings.ToLower(msg), "login") || strings.Contains(msg, "логин") {
			return verifyResult{false, "Кинозал не принял логин/пароль — проверьте их"}
		}
		return verifyResult{false, "Кинозал: " + msg}
	}
	if len(results) == 0 {
		// Пустая выдача при «успешном» логине на практике значит сломанный
		// пайплайн (логин-тест мог дать ложный плюс, без сессии не резолвятся
		// хэши и строки дропаются) — честно говорим «не работает».
		return verifyResult{false, "Логин принят, но пробный поиск пуст — похоже, Кинозал изменился и поиск по нему сейчас не работает"}
	}
	return verifyResult{true, fmt.Sprintf("Вход выполнен — пробный поиск нашёл %d раздач", len(results))}
}
