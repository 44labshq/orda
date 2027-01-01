// Command windows is temporary: does a nil pointer end a program on this machine, and does a larger stack prevent it?
package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

type service interface{ Health() error }

//go:noinline
func health(s service) error { return s.Health() }

//go:noinline
func growStack(i int) byte {
	var room [64 << 10]byte
	return room[i]
}

func use(grow bool) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if grow {
			growStack(0)
		}
		defer func() { _ = recover() }()
		_ = health(nil)
	}()
	<-done
}

func main() {
	if len(os.Args) > 1 {
		use(os.Args[1] == "larger")
		return
	}
	kernel := syscall.NewLazyDLL("kernel32.dll")
	features, _, _ := kernel.NewProc("GetEnabledXStateFeatures").Call()
	var size uint32
	_, _, _ = kernel.NewProc("InitializeContext").Call(0, 0x10005f, 0, uintptr(unsafe.Pointer(&size)))
	fmt.Printf("RESULT processor state %#x, AMX %v, %d bytes to save it\n", features, features&(1<<18) != 0, size)
	for _, stack := range []string{"small", "larger"} {
		ended := 0
		for range 20 {
			if exec.Command(os.Args[0], stack).Run() != nil {
				ended++
			}
		}
		fmt.Printf("RESULT %s stack: a nil pointer ended the program %d of 20 times\n", stack, ended)
		if stack == "small" && ended > 0 {
			_ = os.WriteFile("affected", nil, 0o600)
		}
	}
}
