package configstore

import "context"

// ReadForAdmission holds the existing configuration transaction boundary until
// release. Callers may consume a permission under it, then release before I/O.
// CompareAndSave, including another Store instance, cannot revoke that snapshot
// between validation and consumption. This is not an execution lease.
func (s *Store) ReadForAdmission(ctx context.Context) (AppConfig, func(), error) {
	doc, release, err := s.loadExclusive(ctx)
	if err != nil {
		return AppConfig{}, nil, err
	}
	return doc, func() { _ = release() }, nil
}
