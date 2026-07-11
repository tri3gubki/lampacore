// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"net/http"
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// Регрессия AUDIT-2026-07-09 F7: «Скачать» поверх уже смотрящегося
// (online-кэш) обязан делать раздачу постоянной. Дубликат-add с категорией
// download повышает существующую online-запись; понижение постоянной в
// online при обратном дубликате запрещено.
func TestDuplicateAddPromotesWatchCacheToPermanent(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	ih := metainfo.NewHashFromHex("dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c")
	magnet := samples[ih]

	// Существующая запись «Смотреть» = online-кэш.
	require.NoError(t, ctrl.db.CreateTorrent(&api.Torrent{
		Hash:     ih,
		Magnet:   magnet,
		Name:     "Big Buck Bunny",
		Category: utils.Ptr(watchCategory),
		Storage:  utils.Ptr(api.File),
	}))

	spec, err := torrent.TorrentSpecFromMagnetUri(magnet)
	require.NoError(t, err)
	to, _, err := ctrl.client.AddTorrentSpec(spec)
	require.NoError(t, err)
	defer func() { to.Drop(); <-to.Closed() }()

	// Дубликат-add «Скачать» → Conflict (как раньше), но категория повышена.
	_, err = ctrl.createTorrentInDBLocked(to, api.TorrentAdd{
		Magnet:   &magnet,
		Storage:  utils.Ptr(api.File),
		Category: utils.Ptr("download"),
	})
	var apiErr api.Error
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusConflict, apiErr.Code)

	rec, err := ctrl.db.GetTorrent(ih)
	require.NoError(t, err)
	assert.Equal(t, "download", utils.Val(rec.Category), "online-кэш должен стать постоянным")

	// Обратный дубликат («Смотреть» поверх сохранённого) НЕ понижает категорию.
	_, err = ctrl.createTorrentInDBLocked(to, api.TorrentAdd{
		Magnet:   &magnet,
		Storage:  utils.Ptr(api.File),
		Category: utils.Ptr(watchCategory),
	})
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusConflict, apiErr.Code)

	rec, err = ctrl.db.GetTorrent(ih)
	require.NoError(t, err)
	assert.Equal(t, "download", utils.Val(rec.Category), "постоянная запись не должна деградировать в online")
}
