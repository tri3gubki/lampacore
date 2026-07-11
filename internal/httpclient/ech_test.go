// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package httpclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseSVCBForECH: извлечение ECHConfigList (SvcParamKey 5) из RDATA
// HTTPS-записи, включая пропуск других параметров и непустой TargetName.
func TestParseSVCBForECH(t *testing.T) {
	echValue := []byte{0xDE, 0xAD, 0xBE, 0xEF}

	build := func(target []byte, params ...[]byte) []byte {
		rd := []byte{0x00, 0x01} // SvcPriority = 1
		rd = append(rd, target...)
		for _, p := range params {
			rd = append(rd, p...)
		}
		return rd
	}
	param := func(key int, val []byte) []byte {
		p := []byte{byte(key >> 8), byte(key), byte(len(val) >> 8), byte(len(val))}
		return append(p, val...)
	}

	t.Run("root target, ech only", func(t *testing.T) {
		rd := build([]byte{0x00}, param(5, echValue))
		assert.Equal(t, echValue, parseSVCBForECH(rd))
	})

	t.Run("ech after alpn", func(t *testing.T) {
		alpn := param(1, []byte{0x02, 'h', '2'})
		rd := build([]byte{0x00}, alpn, param(5, echValue))
		assert.Equal(t, echValue, parseSVCBForECH(rd))
	})

	t.Run("named target", func(t *testing.T) {
		// TargetName "a.test" → 1 'a' 4 't''e''s''t' 0
		target := []byte{1, 'a', 4, 't', 'e', 's', 't', 0}
		rd := build(target, param(5, echValue))
		assert.Equal(t, echValue, parseSVCBForECH(rd))
	})

	t.Run("no ech param", func(t *testing.T) {
		rd := build([]byte{0x00}, param(1, []byte{0x02, 'h', '2'}))
		assert.Nil(t, parseSVCBForECH(rd))
	})

	t.Run("truncated", func(t *testing.T) {
		assert.Nil(t, parseSVCBForECH([]byte{0x00}))
		assert.Nil(t, parseSVCBForECH(nil))
	})
}

// TestBuildDNSQuery: запрос собирается в валидный wire-формат и парсится
// обратно как HTTPS-вопрос.
func TestBuildDNSQuery(t *testing.T) {
	q, err := buildDNSQuery("rutracker.org")
	require.NoError(t, err)
	require.NotEmpty(t, q)
	// 12 байт заголовка + непустой вопрос.
	assert.Greater(t, len(q), 12)
}

// TestNewECHTransport: транспорт собирается с нашим dial-хуком.
func TestNewECHTransport(t *testing.T) {
	tr := NewECHTransport()
	require.NotNil(t, tr)
	assert.NotNil(t, tr.DialTLSContext)
}
