//go:build windows

package localpipe

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func testName(t *testing.T) string {
	return Name(filepath.Join(t.TempDir(), "bee.json"))
}

func TestListenAndDial(t *testing.T) {
	name := testName(t)
	listener, err := Listen(name)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				fmt.Fprintf(conn, "echo %s", line)
			}()
		}
	}()
	// More than one client in a row: the listener keeps an instance waiting.
	for i := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn, err := Dial(ctx, name)
		cancel()
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		fmt.Fprintf(conn, "hello %d\n", i)
		reply, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		if want := fmt.Sprintf("echo hello %d\n", i); reply != want {
			t.Fatalf("reply %q, want %q", reply, want)
		}
	}
}

func TestListenRefusesAPipeThatExists(t *testing.T) {
	name := testName(t)
	first, err := Listen(name)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := Listen(name); err == nil {
		second.Close()
		t.Fatal("a second listener took a pipe that already exists")
	}
}

func TestPipeIsOnlyForThisUser(t *testing.T) {
	name := testName(t)
	listener, err := Listen(name)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// The listener offers an instance to connect to only while it accepts.
	go func() {
		if conn, err := listener.Accept(); err == nil {
			conn.Close()
		}
	}()
	var handle windows.Handle
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		handle, err = windows.CreateFile(windows.StringToUTF16Ptr(name), windows.READ_CONTROL, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	sd, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	me, err := currentUser()
	if err != nil {
		t.Fatal(err)
	}
	// One allow entry, for this user; the generic right may read back as the
	// pipe's own rights.
	got := sd.String()
	if !strings.HasPrefix(got, "D:P(A;;") || !strings.HasSuffix(got, ";;;"+me+")") || strings.Count(got, "(") != 1 {
		t.Fatalf("pipe security %s, want only %s", got, me)
	}
}

func TestNameIgnoresCaseAndSpelling(t *testing.T) {
	dir := t.TempDir()
	a := Name(filepath.Join(dir, "bee.json"))
	b := Name(strings.ToUpper(dir) + `\.\BEE.JSON`)
	if a != b {
		t.Fatalf("%s != %s", a, b)
	}
	if !strings.HasPrefix(a, Prefix) {
		t.Fatal(a)
	}
	// A relative path names the same pipe as its absolute form.
	wd, _ := os.Getwd()
	if Name("bee.json") != Name(filepath.Join(wd, "bee.json")) {
		t.Fatal("relative path named another pipe")
	}
}

func TestDialWithoutAListener(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if conn, err := Dial(ctx, testName(t)); err == nil {
		conn.Close()
		t.Fatal("dialled a pipe nobody serves")
	} else if errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
