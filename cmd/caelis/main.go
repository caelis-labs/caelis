package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/caelis-labs/caelis/agent-sdk/tool/codemode/gojaexec"
	"github.com/caelis-labs/caelis/internal/bootstrap"
	"github.com/caelis-labs/caelis/internal/cli"
)

func main() {
	if code, handled := bootstrap.RunShellWorker(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	if len(os.Args) == 2 && os.Args[1] == gojaexec.WorkerArgument {
		os.Exit(gojaexec.WorkerMain())
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := runMain(
		ctx,
		os.Args[1:],
		os.Stdin,
		os.Stdout,
		os.Stderr,
		bootstrap.MaybeRunInternalHelper,
		cli.Run,
	)
	if code != 0 {
		os.Exit(code)
	}
}

type helperRunner func([]string) bool
type cliRunner func(context.Context, []string, io.Reader, io.Writer, io.Writer) error

func runMain(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	runHelper helperRunner,
	runCLI cliRunner,
) int {
	if runHelper != nil && runHelper(args) {
		return 0
	}
	if runCLI == nil {
		return 0
	}
	if err := runCLI(ctx, args, stdin, stdout, stderr); err != nil {
		var reported *cli.ReportedError
		if !errors.As(err, &reported) {
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	return 0
}
