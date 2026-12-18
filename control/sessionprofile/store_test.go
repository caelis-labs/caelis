package sessionprofile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
)

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}
func testProfile() Profile {
	return Profile{Version: "v1", Model: "test/model", ToolsVersion: "tools-v1", Execution: "tools-only"}
}

type testPrincipal struct{ Scope }

func testOwner(t *testing.T, s *Store, seed int) testPrincipal {
	t.Helper()
	return testPrincipal{PrincipalScope(fmt.Sprintf("principal-%d", seed))}
}
func testBinding(t *testing.T, s *Store, c testPrincipal, id string) Binding {
	t.Helper()
	b := Binding{Scope: c.Scope, SessionID: id, Profile: testProfile(), CreationDigest: "creation-" + id}
	if err := s.PutBinding(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	return b
}
func assertError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestProfileStoreConfiguresReplacementConnection(t *testing.T) {
	store, _ := testStore(t)
	store.db.SetMaxIdleConns(0)

	var timeout int
	if err := store.db.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("replacement profile connection busy_timeout = %d, error %v", timeout, err)
	}
}

func TestLegacyProfileFieldsAreReadableWithoutAuthority(t *testing.T) {
	store, path := testStore(t)
	owner := testOwner(t, store, 1)
	binding := testBinding(t, store, owner, "legacy-instructions")
	for table, sets := range map[string]string{
		"session_profiles":       `["artifacts"]`,
		"session_configurations": `["web","artifacts","planning"]`,
	} {
		if _, err := store.db.ExecContext(t.Context(), "UPDATE "+table+
			" SET body=json_set(body, '$.profile.instructions', 'legacy marker', '$.profile.tool_sets', json(?)) WHERE session=?", sets, binding.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	loaded, err := reopened.GetBinding(t.Context(), owner.Scope, binding.SessionID)
	if err != nil || loaded.CreationDigest != binding.CreationDigest || loaded.Profile.Model != binding.Profile.Model {
		t.Fatalf("legacy binding = %+v, %v", loaded, err)
	}
	configuration, err := reopened.ConfigurationRevision(t.Context(), owner.Scope, binding.SessionID, 1)
	if err != nil || configuration.Profile.Model != binding.Profile.Model {
		t.Fatalf("legacy configuration = %+v, %v", configuration, err)
	}
	for _, tc := range []struct {
		value any
		want  string
	}{
		{loaded, `"tool_sets":[]`},
		{configuration, `"tool_sets":["web","planning"]`},
	} {
		raw, err := json.Marshal(tc.value)
		if err != nil || bytes.Contains(raw, []byte(`"instructions"`)) || !bytes.Contains(raw, []byte(tc.want)) {
			t.Fatalf("legacy field returned on readback: %s, %v", raw, err)
		}
	}
}

func TestA05ProfileRejectsInheritedAndIncompleteAuthority(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Profile)
		want   error
	}{
		{"version", func(p *Profile) { p.Version = "" }, ErrInvalid},
		{"model", func(p *Profile) { p.Model = "" }, ErrInvalid},
		{"tools-version", func(p *Profile) { p.ToolsVersion = " " }, ErrInvalid},
		{"execution", func(p *Profile) { p.Execution = "" }, ErrInvalid},
		{"all-inheritance", func(p *Profile) { p.Inherit = Inheritance{true, true, true, true} }, ErrUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { p := testProfile(); tc.change(&p); assertError(t, ValidateProfile(p), tc.want) })
	}
	err := ValidateSource(Source{Kind: "background", OperationID: "job"})
	assertError(t, err, ErrUnsupported)
	if errorcode.CodeOf(err) != errorcode.Unsupported {
		t.Fatal("unsupported code missing")
	}
}

func TestA08ResourcesImmutableScopedVerifiedAndReopen(t *testing.T) {
	s, path := testStore(t)
	c := testOwner(t, s, 1)
	b := testBinding(t, s, c, "s")
	other := testOwner(t, s, 2)
	otherBinding := testBinding(t, s, c, "other-session")
	testBinding(t, s, other, "foreign")
	content := []byte("immutable resource\x00bytes")
	r := Resource{ID: "legacy", SessionID: b.SessionID, Name: "file.txt", MediaType: "text/plain", Size: int64(len(content)), SHA256: digestBytes(content)}
	body, err := encode(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO session_resources(id,principal,session,operation,digest,body,data) VALUES(?,?,?,?,?,?,?)", r.ID, c.PrincipalID, b.SessionID, "old", digestBytes(body), body, content); err != nil {
		t.Fatal(err)
	}
	for _, foreign := range []struct {
		scope   Scope
		session string
	}{{other.Scope, b.SessionID}, {c.Scope, otherBinding.SessionID}} {
		_, _, err = s.ReadResource(t.Context(), foreign.scope, foreign.session, r.ID)
		assertError(t, err, ErrNotFound)
	}
	if err = s.ArchiveBinding(t.Context(), c.Scope, b.SessionID); err != nil {
		t.Fatal(err)
	}
	got, read, err := s.ReadResource(t.Context(), c.Scope, b.SessionID, r.ID)
	if err != nil || got != r || !bytes.Equal(read, content) {
		t.Fatalf("revoked resource read %+v %q %v", got, read, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, read, err = reopened.ReadResource(t.Context(), c.Scope, b.SessionID, r.ID)
	if err != nil || got != r || !bytes.Equal(read, content) {
		t.Fatalf("resource reopen %+v %q %v", got, read, err)
	}
	expired := r
	expiry := reopened.now()
	expired.ExpiresAt = &expiry
	body, err = encode(expired)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.db.Exec("UPDATE session_resources SET body=? WHERE id=?", body, r.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = reopened.ReadResource(t.Context(), c.Scope, b.SessionID, r.ID)
	assertError(t, err, ErrResourceExpired)
	if _, err = reopened.db.Exec(`UPDATE session_resources SET data=? WHERE id=?`, []byte("corrupted"), r.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = reopened.ReadResource(t.Context(), c.Scope, b.SessionID, r.ID)
	assertError(t, err, ErrInvalid)
}
