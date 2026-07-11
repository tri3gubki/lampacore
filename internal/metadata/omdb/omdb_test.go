// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package omdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetParsesRatings(t *testing.T) {
	cache = map[string]cacheEntry{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("apikey") != "KEY" || r.URL.Query().Get("i") != "tt1234567" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":"True","imdbRating":"8.5","imdbVotes":"1,200,000","Metascore":"78","Ratings":[{"Source":"Internet Movie Database","Value":"8.5/10"},{"Source":"Rotten Tomatoes","Value":"95%"},{"Source":"Metacritic","Value":"78/100"}]}`))
	}))
	defer srv.Close()
	baseURL = srv.URL + "/"

	r, ok := Get(context.Background(), "tt1234567", "KEY")
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if r.IMDb != "8.5" || r.RT != "95%" || r.Metacritic != "78" || r.IMDbVotes != "1,200,000" {
		t.Errorf("ratings = %+v", r)
	}
}

func TestGetEmptyKeyOrID(t *testing.T) {
	if _, ok := Get(context.Background(), "tt1", ""); ok {
		t.Error("empty key → ok=true, want false")
	}
	if _, ok := Get(context.Background(), "", "KEY"); ok {
		t.Error("empty id → ok=true, want false")
	}
}

func TestGetNotFound(t *testing.T) {
	cache = map[string]cacheEntry{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Response":"False","Error":"Incorrect IMDb ID."}`))
	}))
	defer srv.Close()
	baseURL = srv.URL + "/"

	if _, ok := Get(context.Background(), "tt0000000", "KEY"); ok {
		t.Error("not-found → ok=true, want false")
	}
}

func TestGetAllNA(t *testing.T) {
	cache = map[string]cacheEntry{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Response":"True","imdbRating":"N/A","imdbVotes":"N/A","Metascore":"N/A","Ratings":[]}`))
	}))
	defer srv.Close()
	baseURL = srv.URL + "/"

	if _, ok := Get(context.Background(), "tt7777777", "KEY"); ok {
		t.Error("all-N/A → ok=true, want false")
	}
}
