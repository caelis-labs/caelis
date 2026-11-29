package runtimeinput

import "context"

type managedProvenanceKey struct{}

// WithManagedProvenance marks the Chat assembly shared with built-in compaction.
// Custom engines retain their own model-visible input contract.
func WithManagedProvenance(ctx context.Context) context.Context {
	return context.WithValue(ctx, managedProvenanceKey{}, struct{}{})
}

// HasManagedProvenance reports whether Chat should expose recorded input origin.
func HasManagedProvenance(ctx context.Context) bool {
	_, enabled := ctx.Value(managedProvenanceKey{}).(struct{})
	return enabled
}
