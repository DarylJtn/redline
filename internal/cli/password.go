package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/croutoncreations/redline/internal/apiclient"
	"github.com/croutoncreations/redline/internal/dashboardpassword"
)

const passwordUsage = "usage: redline password <set|clear --yes>"

// runPassword sets or removes the password for the dashboard's sign-in page.
// The password is never accepted as an argument, where other programs and the
// shell history could see it.
func runPassword(client apiclient.Client, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	method, body, done := "", any(nil), ""
	switch {
	case len(args) == 1 && args[0] == "set":
		password, err := readNewPassword(stdin, stderr)
		if err == nil {
			err = dashboardpassword.Validate(password)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		method, body = http.MethodPut, map[string]string{"password": password}
		done = "Dashboard password set. Every browser has been signed out."
	case len(args) == 1 && args[0] == "clear":
		fmt.Fprintln(stderr, "this removes password sign-in and signs out every browser; add --yes to continue")
		return 1
	case len(args) == 2 && args[0] == "clear" && args[1] == "--yes":
		method = http.MethodDelete
		done = "Dashboard password removed. Every browser has been signed out."
	default:
		fmt.Fprintln(stderr, passwordUsage)
		return 1
	}
	if err := client.Do(context.Background(), method, "/v1/dashboard-password", body, nil); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, done)
	return 0
}

// readNewPassword asks twice, without showing what is typed, in a terminal.
// Otherwise it reads one line, for scripts.
func readNewPassword(stdin io.Reader, prompts io.Writer) (string, error) {
	reader := bufio.NewReader(io.LimitReader(stdin, 4<<10))
	file, ok := stdin.(*os.File)
	if !ok || !isCharDevice(file) {
		return readPasswordLine(reader)
	}
	restore, err := hideTyping(file)
	if err != nil {
		return "", fmt.Errorf("cannot hide what you type here: %w (with Docker, use docker exec -it)", err)
	}
	defer restore()
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupted)
	go func() {
		<-interrupted
		restore()
		os.Exit(130)
	}()
	fmt.Fprintf(prompts, "New dashboard password (at least %d characters; nothing shows as you type): ", dashboardpassword.MinLength)
	first, err := readPasswordLine(reader)
	fmt.Fprintln(prompts)
	if err != nil {
		return "", err
	}
	if err := dashboardpassword.Validate(first); err != nil {
		return "", err
	}
	fmt.Fprint(prompts, "Same password again: ")
	second, err := readPasswordLine(reader)
	fmt.Fprintln(prompts)
	if err != nil {
		return "", err
	}
	if first != second {
		return "", errors.New("the two passwords did not match; nothing was changed")
	}
	return first, nil
}

func readPasswordLine(reader *bufio.Reader) (string, error) {
	line, err := reader.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", errors.New("no password was entered")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func isCharDevice(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
