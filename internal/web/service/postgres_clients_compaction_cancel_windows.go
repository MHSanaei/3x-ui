//go:build windows

package service

import "os/exec"

func configurePostgresClientsCommandCancellation(*exec.Cmd) {}
