// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEventsStream: /events отдаёт text/event-stream, первый снапшот приходит
// сразу (не через секунду), JSON валиден и содержит обе секции.
func TestEventsStream(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	server := httptest.NewServer(ctrl.SetupRouter())
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/events", nil)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	assert.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))

	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	require.NoError(t, err, "первый снапшот должен прийти сразу")
	require.True(t, strings.HasPrefix(line, "data: "), "SSE-строка должна начинаться с data:")

	var snap eventSnapshot
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(line), "data: ")), &snap))
	assert.NotNil(t, snap.Downloads)
	assert.NotNil(t, snap.Streams)

	// Отмена контекста (клиент ушёл) должна завершить handler без зависания —
	// читаем до ошибки.
	cancel()
	deadline := time.After(3 * time.Second)
	done := make(chan struct{})
	go func() {
		for {
			if _, err := reader.ReadString('\n'); err != nil {
				close(done)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-deadline:
		t.Fatal("handler не завершился после отключения клиента")
	}
}
