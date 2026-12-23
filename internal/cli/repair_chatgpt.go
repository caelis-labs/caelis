package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/caelis-labs/caelis/control/modelconfig/chatgptauth"
)

func repairChatGPT(ctx context.Context, args []string, out io.Writer) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("repair-chatgpt", flag.ContinueOnError)
	flags.SetOutput(out)
	store := flags.String("store-dir", envOr("CAELIS_STORE_DIR", defaultStoreDir(cwd)), "Host store directory")
	confirm := flags.Bool("confirm", false, "Move damaged credentials into a private backup and allow a fresh registration")
	if err = flags.Parse(args); err != nil {
		return err
	}
	if !*confirm || flags.NArg() != 0 {
		return errors.New("to back up damaged credentials and register again, run caelis repair-chatgpt --confirm on the Host")
	}
	backup, err := chatgptauth.QuarantineDamaged(ctx, *store)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Private backup saved at %q. Disconnect the old grant in ChatGPT Settings, then run /connect chatgpt.\n", backup)
	return err
}
