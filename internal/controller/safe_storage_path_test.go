// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import "testing"

// Регрессия AUDIT-2026-07-09 S10: путь удаления данных торрента обязан
// оставаться строго внутри хранилища — info.Name недоверенный.
func TestSafeStorageSubpath(t *testing.T) {
	root := "/data/downloads"
	ok := func(name, want string) {
		t.Helper()
		p, valid := safeStorageSubpath(root, name)
		if !valid || p != want {
			t.Fatalf("name %q: want %q, got %q valid=%v", name, want, p, valid)
		}
	}
	bad := func(name string) {
		t.Helper()
		if p, valid := safeStorageSubpath(root, name); valid {
			t.Fatalf("name %q должен отклоняться, получил %q", name, p)
		}
	}

	ok("Movie (2024)", "/data/downloads/Movie (2024)")
	ok("Show/..thing", "/data/downloads/Show/..thing") // легальные точки в имени
	bad("")                                            // RemoveAll(root) = снос всего хранилища
	bad(".")
	bad("..")
	bad("../outside")
	bad("a/../../outside")
	bad("  ")
}
