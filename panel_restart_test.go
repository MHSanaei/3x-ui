package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"

	"github.com/robfig/cron/v3"
)

func TestPanelRestartDeadlineFencesBlockedWorkers(t *testing.T) {
	for _, phase := range []string{"cron drain", "event subscribers"} {
		t.Run(phase, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var enteredOnce, releaseOnce sync.Once
			block := func() {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(unblock)

			var drain func()
			switch phase {
			case "cron drain":
				c := cron.New()
				if _, err := c.AddFunc("@every 1s", block); err != nil {
					t.Fatal(err)
				}
				c.Start()
				drain = func() { <-c.Stop().Done() }
			case "event subscribers":
				bus := eventbus.New(4)
				bus.Subscribe("restart-test", func(eventbus.Event) { block() })
				bus.Publish(eventbus.Event{Type: eventbus.EventNodeDown})
				drain = bus.Stop
			}
			var drainOnce sync.Once
			drained := make(chan struct{})
			stop := func() error {
				drainOnce.Do(func() { drain(); close(drained) })
				return nil
			}
			t.Cleanup(func() { unblock(); _ = stop() })
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("old worker never started")
			}

			newGeneration := make(chan struct{})
			_, err := runPanelRestart(nil, 50*time.Millisecond,
				panelRestartPhase{phase, stop},
				panelRestartPhase{"panel startup", func() error { close(newGeneration); return nil }},
			)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), phase) {
				t.Fatalf("blocked %s: %v", phase, err)
			}
			unblock()
			<-drained
			select {
			case <-newGeneration:
				t.Fatal("new workers started after a failed drain")
			case <-time.After(75 * time.Millisecond):
			}
		})
	}
}

func TestPanelRestartStillAcceptsTerminationDuringDrain(t *testing.T) {
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release); <-finished })
	signals := make(chan os.Signal, 2)
	result := make(chan error, 1)
	go func() {
		_, err := runPanelRestart(signals, 3*time.Second, panelRestartPhase{"panel shutdown", func() error {
			close(entered)
			<-release
			close(finished)
			return nil
		}})
		result <- err
	}()
	<-entered
	signals <- syscall.SIGHUP
	signals <- syscall.SIGTERM
	select {
	case err := <-result:
		if !errors.Is(err, errPanelRestartInterrupted) {
			t.Fatalf("termination during drain: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("termination waited for the blocked drain")
	}
}

func TestPanelRestartDoesNotStartListenersAfterShutdownFailure(t *testing.T) {
	failure := errors.New("old listener did not drain")
	started := false
	_, err := runPanelRestart(nil, time.Second,
		panelRestartPhase{"panel shutdown", func() error { return failure }},
		panelRestartPhase{"panel startup", func() error { started = true; return nil }},
	)
	if started || !errors.Is(err, failure) {
		t.Fatalf("started=%t, error=%v", started, err)
	}
}
