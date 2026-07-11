// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"
)

// Регрессия AUDIT-2026-07-09 P6: руны вне cp1251 (кандзи аниме-оригиналов)
// не должны валить транскод ЦЕЛИКОМ — раньше энкодер ошибался, запрос уходил
// в browse.php сырым UTF-8, и трекер отдавал тихий ноль.
func TestTranscodeQueryReplacesUnsupportedRunes(t *testing.T) {
	// Чисто кириллический запрос — байт-в-байт cp1251.
	got := transcodeQuery("матрица", "windows-1251")
	want, _ := charmap.Windows1251.NewEncoder().String("матрица")
	if got != want {
		t.Fatalf("кириллица должна транскодироваться как раньше")
	}

	// Смешанный запрос с кандзи: кириллица сохраняется в cp1251, кандзи
	// заменяются, НЕ возвращается исходный UTF-8 целиком.
	mixed := transcodeQuery("Атака титанов 進撃の巨人", "windows-1251")
	prefix, _ := charmap.Windows1251.NewEncoder().String("Атака титанов ")
	if !strings.HasPrefix(mixed, prefix) {
		t.Fatalf("кириллическая часть должна остаться в cp1251, got %q", mixed)
	}
	if strings.Contains(mixed, "進") {
		t.Fatalf("кандзи не должны уходить сырым UTF-8, got %q", mixed)
	}

	// Незнакомая кодировка — как раньше, без изменений.
	if transcodeQuery("abc", "utf-8") != "abc" {
		t.Fatalf("незнакомая кодировка должна возвращать строку как есть")
	}
}
