<!--
SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)

SPDX-License-Identifier: MIT
-->

# PalinkaCore

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![REUSE compliant](https://img.shields.io/badge/REUSE-compliant-brightgreen)](https://reuse.software/)
[![Tag](https://img.shields.io/github/v/tag/tri3gubki/palinkacore?label=version)](https://github.com/tri3gubki/palinkacore/tags)
[![CI](https://github.com/tri3gubki/palinkacore/actions/workflows/test.yml/badge.svg)](https://github.com/tri3gubki/palinkacore/actions/workflows/test.yml)

Go-бэкенд медиацентра [PALINKA](https://github.com/tri3gubki/palinka): торрент-поиск, загрузки, догоняющий стрим и серверная TMDB-агрегация — **один сервис, один том данных, отдельный торрент-клиент не нужен.**

Наружу не публикуется: фронт проксирует его через единый origin (`/lc/*`), снаружи открыт только веб-порт.

## Что умеет

- **Поиск раздач.** Агрегатор источников с фан-аутом, дедупом по infohash и per-source диагностикой. Два движка:
  - `cardigann/` — свой скрапер приватных трекеров по YAML-определению (форма-логин, HTML-парсинг, cp1251, резолв magnet, гейт по качеству и реальному битрейту). Активный источник — **Kinozal**.
  - `jacred/` — клиент JacRed-протокола; им отвечает [mytracker](https://github.com/tri3gubki/mytracker), локальный индекс RuTracker.
- **«Смотреть» = загрузка.** qBittorrent-совместимый API `/api/v2/torrents/*` со встроенным загрузчиком — отдельный клиент не нужен. Закачка последовательная, окно приоритетов едет за позицией плеера.
- **Догоняющий стрим.** `/stream` с преload-гейтом (смотреть можно до конца закачки), `/files/*` для готовых файлов, `/hls/*` — склейка внешних русских аудиодорожек с видео на лету (`ffmpeg -c copy`, работает и в догоняющем режиме).
- **Серверная TMDB-агрегация.** Лента Главной `/api/v1/home` (кэш + prewarm), карточки, кэширующий прокси с SSRF-гардом. Рейтинги IMDb/RT/Metacritic через OMDb; подборки обогащаются сигналами Trakt (watched/collected за неделю).
- **Самонастройка из UI.** Ключи, учётки трекеров, папка хранилища и флаг мастера первого запуска живут в настройках (BBolt) и правятся из интерфейса — не через окружение. `/api/v1/fs/list` листает доступные папки для выбора хранилища; `/api/v1/verify` тестирует учётку Kinozal и ключи OMDb/Trakt с понятным ответом.
- **Кросс-девайс состояние.** Прогресс, история и избранное (`/api/v1/state`, `/api/v1/history`, BBolt) едины на всех устройствах.
- **Жизненный цикл кэша.** Онлайн-просмотры удаляются сами через 48 ч после последнего просмотра; явные загрузки хранятся навсегда.

## API

Полный контракт — OpenAPI: [`api/api.yaml`](api/api.yaml); живая документация — Swagger UI на `<origin>/lc/swagger/`. JSON-эндпоинты v1 обслуживаются кодом, сгенерированным из спеки (oapi-codegen), каждый запрос проходит OpenAPI-валидатор. Эмуляция qBittorrent (form-encoded), SSE и стриминговые wildcard-маршруты помечены в спеке тегом `compat`: они задокументированы, но обслуживаются прямыми хендлерами со своей валидацией. Правки спеки → `go generate ./internal/api/`.

## Запуск

Рекомендуемый способ — в составе стека PALINKA из готовых образов: см. [tri3gubki/palinka](https://github.com/tri3gubki/palinka).

### Только бэкенд (разработка)

```sh
go build ./... && go test ./...
go build -o build/palinkacore ./cmd/palinkacore
./build/palinkacore -port 8093 -data-dir ./data
curl localhost:8093/echo
```

### Настройки и источники

Учётки трекеров и ключи вводятся в интерфейсе PALINKA (Настройки), но их можно задать и напрямую — они лежат в BBolt-томе и переживают рестарт:

```sh
curl -X PATCH http://localhost:8095/lc/api/v1/settings -H 'Content-Type: application/json' -d '{
  "file_storage_path": "/downloads",
  "enable_downloader": true,
  "omdb_api_key": "...",
  "search_sources": [{"id":"kinozal","type":"cardigann","enabled":true,"username":"USER","password":"PASS"}]
}'
```

Секреты (password / api_key / cookie / omdb_api_key / trakt_client_id) маскируются при чтении и никогда не сохраняются как маска. Ключи можно задать и через окружение как фолбэк: `PALINKACORE_TMDB_API_KEY` (есть публичный дефолт), `PALINKACORE_OMDB_API_KEY`, `PALINKACORE_TRAKT_CLIENT_ID` — все опциональны, настройка из UI приоритетнее.

### Live-тест парсера Kinozal

```sh
KINOZAL_LIVE=1 KINOZAL_USER=USER KINOZAL_PASS=PASS go test -run TestKinozalLive ./internal/indexers/cardigann/
```

## Происхождение

PalinkaCore начинался как форк [TorrPlay](https://github.com/torrplay/torrplay) — торрент-стримера на Go с memory-managed хранилищем кусков. От TorrPlay унаследованы ядро стриминга (anacrolix/torrent + LRU-кэш кусков в памяти), OpenAPI-каркас контроллера и qBittorrent/TorrServer-совместимые эндпоинты. Поверх выросли собственный поисковый слой (cardigann-движок, JacRed-клиент), последовательный загрузчик с догоняющим стримом, HLS-склейка внешних аудиодорожек, серверная TMDB-агрегация и кросс-девайс состояние. Спасибо автору TorrPlay за отличную основу.

Атрибуция по стандарту [REUSE](https://reuse.software): унаследованные от TorrPlay файлы несут его копирайт в SPDX-заголовке, изменённые — оба копирайта, новые — только PalinkaCore.

## Лицензия

MIT (см. [LICENSE](LICENSE)). © 2026 tri3gubki; код, унаследованный от TorrPlay, — © 2026 TorrPlay.
