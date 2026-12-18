package sessionprofile

import (
	"context"
	"encoding/json"
	"fmt"
)

// maxResourceBytes bounds one immutable resource. Bytes stay in SQLite; resource
// names and IDs never become filesystem paths inside this package.
const maxResourceBytes = 8 << 20

// ReadResource is the read-only archive for previously delivered Session files.
// Keep it while retained transcripts reference these opaque IDs.
func (s *Store) ReadResource(ctx context.Context, scope Scope, session, id string) (Resource, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.binding(ctx, scope, session); err != nil {
		return Resource{}, nil, err
	}
	var body, data []byte
	err := s.db.QueryRowContext(ctx, `SELECT body,data FROM session_resources WHERE id=? AND principal=? AND session=?`, id, scope.PrincipalID, session).Scan(&body, &data)
	if err != nil {
		return Resource{}, nil, notFound(err)
	}
	var r Resource
	if err = json.Unmarshal(body, &r); err != nil {
		return Resource{}, nil, err
	}
	if r.ID != id || r.SessionID != session || r.Size != int64(len(data)) || len(data) > maxResourceBytes || r.SHA256 != digestBytes(data) {
		return Resource{}, nil, fmt.Errorf("%w: resource integrity mismatch", ErrInvalid)
	}
	if r.ExpiresAt != nil && !s.now().Before(*r.ExpiresAt) {
		return Resource{}, nil, ErrResourceExpired
	}
	return r, data, nil
}
