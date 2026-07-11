// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Адаптеры сгенерированного сервера (oapi-codegen ServerInterface) для
// Palinka-части API v1. Маршруты этих операций регистрирует HandlerFromMux,
// запросы проходят OpenAPI-валидатор (параметры, enum'ы, тела) ещё до
// хендлера. Сами хендлеры сохраняют собственный разбор запроса (chi.URLParam,
// r.URL.Query()), поэтому поведение идентично прежней прямой регистрации —
// валидатор лишь отсекает мусор на входе.
//
// Compat-операции (эмуляция qBittorrent, SSE, wildcard-стриминг) в спеке
// помечены тегом compat и сюда не генерятся — см. api/cfg.yaml exclude-tags.
package controller

import (
	"net/http"

	"github.com/tri3gubki/palinkacore/internal/api"
)

func (c *Controller) GetHomeFeed(w http.ResponseWriter, r *http.Request, _ api.GetHomeFeedParams) {
	c.handleHome(w, r)
}

func (c *Controller) GetCard(w http.ResponseWriter, r *http.Request, _ api.GetCardParams) {
	c.handleCard(w, r)
}

func (c *Controller) GetRatings(w http.ResponseWriter, r *http.Request, _ api.GetRatingsParams) {
	c.getRatings(w, r)
}

func (c *Controller) VerifyExternal(w http.ResponseWriter, r *http.Request, _ api.VerifyExternalParams) {
	c.verifyExternal(w, r)
}

func (c *Controller) FsList(w http.ResponseWriter, r *http.Request, _ api.FsListParams) {
	c.fsList(w, r)
}

func (c *Controller) LibraryLookup(w http.ResponseWriter, r *http.Request, _ api.LibraryLookupParams) {
	c.libraryLookup(w, r)
}

func (c *Controller) GetStateBulk(w http.ResponseWriter, r *http.Request) {
	c.getState(w, r)
}

func (c *Controller) GetStateEntry(w http.ResponseWriter, r *http.Request, _ string) {
	c.getStateEntry(w, r)
}

func (c *Controller) PutStateEntry(w http.ResponseWriter, r *http.Request, _ string) {
	c.putStateEntry(w, r)
}

func (c *Controller) GetHistoryBulk(w http.ResponseWriter, r *http.Request) {
	c.getHistory(w, r)
}

func (c *Controller) GetHistoryEntry(w http.ResponseWriter, r *http.Request, _ string) {
	c.getHistoryEntry(w, r)
}

func (c *Controller) PutHistoryEntry(w http.ResponseWriter, r *http.Request, _ string) {
	c.putHistoryEntry(w, r)
}

func (c *Controller) GetDownloadsMeta(w http.ResponseWriter, r *http.Request) {
	c.getDownloadsMeta(w, r)
}

func (c *Controller) PutDownloadsMeta(w http.ResponseWriter, r *http.Request, _ string) {
	c.putDownloadsMeta(w, r)
}

func (c *Controller) DeleteDownloadsMeta(w http.ResponseWriter, r *http.Request, _ string) {
	c.deleteDownloadsMeta(w, r)
}
