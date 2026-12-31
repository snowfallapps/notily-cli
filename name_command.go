package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"
)

const nameHelp = `Usage: notily name <action>

View or change this device's display name.

  show       Print the current name
  edit       Enter a new name interactively
  set NAME   Set a name directly, useful in scripts`

func runName(ctx context.Context, client profile, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "show":
		name, err := currentName(ctx, client)
		if err == nil {
			fmt.Println(name)
		}
		return err
	case len(args) == 1 && args[0] == "edit":
		name, err := currentName(ctx, client)
		if err != nil {
			return err
		}
		fmt.Printf("Current name: %s\nNew name (Enter to keep it): ", name)
		line, err := readInput(ctx, func() ([]byte, error) {
			return bufio.NewReaderSize(os.Stdin, 4096).ReadSlice('\n')
		})
		if errors.Is(err, context.Canceled) {
			return errInputCanceled
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read name: %w", err)
		}
		if name := strings.TrimSpace(string(line)); name != "" {
			return setName(ctx, client, name)
		}
		return nil
	case len(args) == 2 && args[0] == "set":
		return setName(ctx, client, args[1])
	default:
		return errors.New("use notily name show, name edit, or name set NAME")
	}
}

func currentName(ctx context.Context, client profile) (string, error) {
	var session struct {
		Name string `json:"endpoint_name"`
	}
	if err := request(ctx, client, http.MethodGet, "/api/auth/session", nil, &session); err != nil {
		return "", err
	}
	if session.Name == "" {
		return "", errors.New("the server did not provide this device's name")
	}
	return session.Name, nil
}

func setName(ctx context.Context, client profile, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 80 || strings.ContainsRune(name, 0) {
		return errors.New("enter a name between 1 and 80 characters")
	}
	input := struct {
		Name string `json:"name"`
	}{Name: name}
	if err := request(ctx, client, http.MethodPatch, "/api/account/endpoints/"+client.ID, input, nil); err != nil {
		return err
	}
	fmt.Printf("Name updated: %s\n", name)
	return nil
}
