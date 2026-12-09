//go:build windows

package adapterhost

import (
	"encoding/binary"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const adapterHostJobHelper = "CAELIS_ADAPTERHOST_JOB_HELPER"

func TestProcessTreeTerminatesDescendants(t *testing.T) {
	const testArg = "-test.run=^TestProcessTreeTerminatesDescendants$"
	switch os.Getenv(adapterHostJobHelper) {
	case "descendant":
		time.Sleep(time.Hour)
		return
	case "parent":
		child := exec.Command(os.Args[0], testArg)
		child.Env = append(os.Environ(), adapterHostJobHelper+"=descendant")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		if err := binary.Write(os.Stdout, binary.LittleEndian, uint32(child.Process.Pid)); err != nil {
			os.Exit(3)
		}
		if err := child.Wait(); err != nil {
			os.Exit(4)
		}
		return
	}

	command := exec.Command(os.Args[0], testArg)
	command.Env = append(os.Environ(), adapterHostJobHelper+"=parent")
	process, err := prepareProcess(command)
	if err != nil {
		t.Fatal(err)
	}
	defer process.Close()
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = killProcess(command, process)
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	if err := process.Started(command); err != nil {
		t.Fatal(err)
	}

	// Read the complete readiness frame before opening the descendant handle.
	type ready struct {
		pid uint32
		err error
	}
	readiness := make(chan ready, 1)
	go func() {
		var result ready
		result.err = binary.Read(stdout, binary.LittleEndian, &result.pid)
		readiness <- result
	}()
	var childPID uint32
	select {
	case result := <-readiness:
		if result.err != nil || result.pid == 0 {
			t.Fatalf("descendant readiness = PID %d, error %v", result.pid, result.err)
		}
		childPID = result.pid
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for descendant readiness")
	}
	child, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, childPID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if event, err := windows.WaitForSingleObject(child, 0); err == nil && event == uint32(windows.WAIT_TIMEOUT) {
			_ = windows.TerminateProcess(child, 1)
		}
		if closeErr := windows.CloseHandle(child); closeErr != nil {
			t.Errorf("close descendant process handle: %v", closeErr)
		}
	}()
	if event, err := windows.WaitForSingleObject(child, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("descendant was not running before Job termination: wait event %#x, error %v", event, err)
	}

	if err := killProcess(command, process); err != nil {
		t.Fatal(err)
	}
	// Termination is expected to produce a non-zero exit status; Wait still
	// has to complete so the descendant check is meaningful.
	_ = command.Wait()
	waited = true
	event, err := windows.WaitForSingleObject(child, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if event != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant still running after Job termination: wait event %#x", event)
	}
}
