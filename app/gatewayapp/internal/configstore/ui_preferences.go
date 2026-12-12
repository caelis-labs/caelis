package configstore

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/control/uipreferences"
)

// LoadUIPreferences returns preferences with product defaults applied.
func (s *Store) LoadUIPreferences(ctx context.Context) (uipreferences.Preferences, error) {
	doc, err := s.LoadContext(ctx)
	return doc.UI.WithDefaults(), err
}

// SaveUIPreferences merges a sparse preference change into the latest revision.
func (s *Store) SaveUIPreferences(ctx context.Context, p uipreferences.Preferences) error {
	if err := p.Validate(); err != nil {
		return err
	}
	for {
		doc, err := s.LoadContext(ctx)
		if err != nil {
			return err
		}
		merged := doc.UI.Merge(p)
		if doc.UI == merged {
			return nil
		}
		doc.UI = merged
		_, err = s.CompareAndSave(ctx, doc)
		// A proven pre-write revision conflict can be retried: reload product
		// configuration and unrelated UI fields, then merge the same sparse update.
		if !errors.Is(err, ErrConfigurationRevisionConflict) {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}
