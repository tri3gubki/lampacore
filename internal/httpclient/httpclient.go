// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package httpclient

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"time"
)

const userAgent = "PalinkaCore/1.0"

// defaultTimeout страхует все вызовы общего клиента (постеры, .torrent по http,
// трекер-листы): без него запрос без дедлайна в контексте (например, parseLink
// с контекстом nginx-запроса) мог висеть бесконечно на молчащем сервере.
// Все потребители качают мелкие ответы — 30с с запасом.
const defaultTimeout = 30 * time.Second

type Client struct {
	client *http.Client
}

func New(opts ...option) *Client {
	client := &Client{client: &http.Client{Timeout: defaultTimeout}}

	for _, opt := range opts {
		opt(client)
	}

	return client
}

type option func(*Client)

func WithJar(jar *cookiejar.Jar) func(*Client) {
	return func(c *Client) {
		c.client.Jar = jar
	}
}

func (c *Client) Do(req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", userAgent)

	return c.client.Do(req)
}

func (c *Client) Get(ctx context.Context, url string) (resp *http.Response, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	return c.Do(req)
}
