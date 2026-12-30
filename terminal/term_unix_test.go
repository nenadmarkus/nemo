//go:build linux || darwin

package terminal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"unsafe"
)

func TestProbeNonTTY(t *testing.T) {
	// Regular file.
	regPath := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(regPath, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := os.Open(regPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if Probe(reg) {
		t.Error("Probe(regular file) = true, want false")
	}

	// Pipe.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	if Probe(pr) {
		t.Error("Probe(pipe) = true, want false")
	}

	// /dev/null (character device, not a tty).
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if Probe(devNull) {
		t.Error("Probe(/dev/null) = true, want false")
	}
}

func TestOpenRestoreSizeAndIoctlNonTTY(t *testing.T) {
	// Invalid fd ioctl returns EBADF.
	var ws winsize
	err := ioctl(^uintptr(0), uintptr(syscall.TIOCGWINSZ), unsafe.Pointer(&ws))
	if !errors.Is(err, syscall.EBADF) {
		t.Errorf("ioctl(invalid fd) = %v, want EBADF", err)
	}

	// Open on non-tty stdin returns ENOTTY.
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	origStdin := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = origStdin }()

	if _, err := Open(); !errors.Is(err, syscall.ENOTTY) {
		t.Errorf("Open(/dev/null) = %v, want ENOTTY", err)
	}

	// Restore on nil is safe.
	var nilTerm *Terminal
	nilTerm.Restore()

	// Size on non-tty falls back to 80x24.
	term := &Terminal{f: devNull}
	if w, h := term.Size(); w != 80 || h != 24 {
		t.Errorf("Size(/dev/null) = (%d, %d), want (80, 24)", w, h)
	}

	// Restore on non-tty Terminal is idempotent.
	origStdout := os.Stdout
	outNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer outNull.Close()
	os.Stdout = outNull
	defer func() { os.Stdout = origStdout }()

	term.Restore()
	term.Restore()
}

// openPTY opens a Linux master/slave pty pair using stdlib syscalls only.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux PTY test only")
	}
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("cannot open /dev/ptmx: %v", err)
	}
	// Unlock slave PTY (TIOCSPTLCK = 0x40045431).
	var unlock int32
	if err := ioctl(ptmx.Fd(), 0x40045431, unsafe.Pointer(&unlock)); err != nil {
		ptmx.Close()
		t.Skipf("TIOCSPTLCK failed: %v", err)
	}
	// Query slave number (TIOCGPTN = 0x80045430).
	var ptyNum uint32
	if err := ioctl(ptmx.Fd(), 0x80045430, unsafe.Pointer(&ptyNum)); err != nil {
		ptmx.Close()
		t.Skipf("TIOCGPTN failed: %v", err)
	}
	sl, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptyNum), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		ptmx.Close()
		t.Skipf("cannot open /dev/pts/%d: %v", ptyNum, err)
	}
	return ptmx, sl
}

func TestPTYProbeOpenSizeRestore(t *testing.T) {
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	if !Probe(slave) {
		t.Fatal("Probe(pty slave) = false, want true")
	}

	// Set window size via TIOCSWINSZ.
	setWS := winsize{Row: 33, Col: 111}
	if err := ioctl(slave.Fd(), uintptr(syscall.TIOCSWINSZ), unsafe.Pointer(&setWS)); err != nil {
		t.Fatalf("TIOCSWINSZ failed: %v", err)
	}

	origStdin, origStdout := os.Stdin, os.Stdout
	outNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer outNull.Close()
	os.Stdin = slave
	os.Stdout = outNull
	defer func() {
		os.Stdin = origStdin
		os.Stdout = origStdout
	}()

	term, err := Open()
	if err != nil {
		t.Fatalf("Open(pty) failed: %v", err)
	}
	defer term.Restore()

	if w, h := term.Size(); w != 111 || h != 33 {
		t.Errorf("Size() = (%d, %d), want (111, 33)", w, h)
	}

	// Verify raw mode cleared ICANON and ECHO, then Restore brings them back.
	var raw syscall.Termios
	if err := ioctl(slave.Fd(), reqReadTermios, unsafe.Pointer(&raw)); err != nil {
		t.Fatal(err)
	}
	if raw.Lflag&(syscall.ICANON|syscall.ECHO) != 0 {
		t.Errorf("raw mode did not clear ICANON|ECHO: Lflag=%#x", raw.Lflag)
	}

	term.Restore()
	term.Restore() // idempotent

	var after syscall.Termios
	if err := ioctl(slave.Fd(), reqReadTermios, unsafe.Pointer(&after)); err != nil {
		t.Fatal(err)
	}
	if after.Lflag != term.orig.Lflag {
		t.Errorf("Restore did not restore Lflag: got %#x, want %#x", after.Lflag, term.orig.Lflag)
	}
}
