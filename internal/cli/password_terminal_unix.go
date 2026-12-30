//go:build !windows

package cli

import (
	"os"
	"os/exec"
)

// hideTyping turns off terminal echo with stty, which every Unix has.
func hideTyping(terminal *os.File) (func(), error) {
	stty := func(argument string) error {
		command := exec.Command("stty", argument)
		command.Stdin = terminal
		return command.Run()
	}
	if err := stty("-echo"); err != nil {
		return nil, err
	}
	return func() { _ = stty("echo") }, nil
}
