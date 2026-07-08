// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package images

import (
	"context"
	"net/http"
)

type ServiceInterface interface {
	Delete(id *string) error
	DownloadImageData(ctx context.Context, url string) ([]byte, error)
	Get(id string) ([]byte, error)
	ListIDs() ([]string, error)
	SaveData(data []byte) (*string, error)
	ServeHTTP(http.ResponseWriter, *http.Request)
}
