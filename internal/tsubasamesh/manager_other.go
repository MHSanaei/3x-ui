//go:build !linux

package tsubasamesh

import (
	"context"
	"errors"
)

type Manager struct{}

var errLinux = errors.New("isolated Tsubasa mesh requires Linux")

func (*Manager) Start(context.Context, Profile) error              { return errLinux }
func (*Manager) Stop(context.Context) error                        { return nil }
func (*Manager) Status(context.Context) (Status, error)            { return Status{}, errLinux }
func (*Manager) InviteRelay(context.Context) (Invitation, error)   { return Invitation{}, errLinux }
func (*Manager) ShareTCP(context.Context, int) (Invitation, error) { return Invitation{}, errLinux }
func (*Manager) Revoke(context.Context, string) error              { return errLinux }
