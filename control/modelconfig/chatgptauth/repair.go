package chatgptauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/platform/filelock"
)

// QuarantineDamaged moves only a positively identified damaged record to a
// unique private backup directory. Call only after explicit user confirmation.
func QuarantineDamaged(ctx context.Context, store string) (string, error) {
	path := DefaultCredentialPath(store)
	if strings.TrimSpace(store) == "" {
		return "", errors.New("a Host store is required")
	}
	lock, err := filelock.Acquire(ctx, path+".lock")
	if err != nil {
		return "", errors.New("cannot lock ChatGPT credentials")
	}
	defer lock.Close()
	if _, err = readStoredCredentials(path); !errors.Is(err, ErrDamaged) {
		return "", errors.New("no damaged ChatGPT record eligible for repair; check Host version and file permissions")
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), "quarantine-")
	if err != nil {
		return "", errors.New("cannot create private ChatGPT backup directory")
	}
	backup := filepath.Join(dir, "auth.json")
	if err = os.Rename(path, backup); err != nil {
		return "", errors.New("cannot quarantine ChatGPT credentials")
	}
	return backup, nil
}
