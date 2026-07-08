// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// apikeys.go — API-ключи внешних метадата-сервисов: OMDb (рейтинги
// IMDb/RT/Metacritic на карточке) и Trakt (сигналы «смотрят/качают» в ленте
// Главной). Вводятся пользователем из интерфейса Palinka (PATCH
// /api/v1/settings → BBolt-том) — докер трогать не нужно; env остаётся
// фолбэком для headless-установок и обратной совместимости. Пусто и в
// настройках, и в env — фича тихо выключена (graceful).
package controller

import "os"

func (c *Controller) omdbAPIKey() string {
	c.mu.RLock()
	s := c.settings
	c.mu.RUnlock()
	if s != nil && s.OmdbAPIKey != nil && *s.OmdbAPIKey != "" {
		return *s.OmdbAPIKey
	}
	return os.Getenv("PALINKACORE_OMDB_API_KEY")
}

func (c *Controller) traktClientID() string {
	c.mu.RLock()
	s := c.settings
	c.mu.RUnlock()
	if s != nil && s.TraktClientID != nil && *s.TraktClientID != "" {
		return *s.TraktClientID
	}
	return os.Getenv("PALINKACORE_TRAKT_CLIENT_ID")
}
