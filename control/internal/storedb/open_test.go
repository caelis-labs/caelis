package storedb

import "testing"

func TestOpenPreservesTemporaryDatabases(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, dsn := range []string{"", ":memory:", "file:control?mode=memory"} {
		db, err := Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })

		var file string
		var timeout int
		err = db.QueryRowContext(t.Context(), `
SELECT file, timeout FROM pragma_database_list, pragma_busy_timeout() WHERE name='main'`).Scan(&file, &timeout)
		if err != nil || file != "" || timeout != 5000 {
			t.Errorf("Open(%q): file = %q, busy_timeout = %d, error %v", dsn, file, timeout, err)
		}
	}
}
