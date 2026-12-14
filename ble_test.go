package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"tinygo.org/x/bluetooth"
)

func TestConnectionParamsDoesNotOverflow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	got := connectionParams(ctx).ConnectionTimeout
	want := bluetooth.NewDuration(maxConnectTimeout)
	if got != want {
		t.Fatalf("timeout = %d, want %d (a uint16 of 625µs units overflows past 41s)", got, want)
	}
}

func TestConnectionParamsUsesTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := time.Duration(connectionParams(ctx).ConnectionTimeout) * 625 * time.Microsecond
	if got < 4*time.Second || got > 5*time.Second {
		t.Fatalf("timeout = %s, want about 5s", got)
	}
}

func TestBluezDevicePath(t *testing.T) {
	got := bluezDevicePath("/org/bluez/hci0", "5C:E7:53:C7:2D:2F")
	want := "/org/bluez/hci0/dev_5C_E7_53_C7_2D_2F"
	if got != want {
		t.Fatalf("path = %s, want %s", got, want)
	}
}

func TestConnectPeripheralReturnsWhenContextIsCancelled(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	oldDial, oldAbort := dialPeripheral, abortPeripheral
	t.Cleanup(func() {
		dialPeripheral = oldDial
		abortPeripheral = oldAbort
	})
	dialPeripheral = func(context.Context, *bluetooth.Adapter, bluetooth.Address) (bluetooth.Device, error) {
		close(started)
		<-release
		return bluetooth.Device{}, errors.New("aborted")
	}
	abortPeripheral = func(bluetooth.Address) { close(release) }

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := connectPeripheral(ctx, nil, bluetooth.Address{})
		errc <- err
	}()
	<-started
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connect still blocked after cancel")
	}
}

func TestConnectPeripheralDoesNotDialACancelledContext(t *testing.T) {
	old := dialPeripheral
	t.Cleanup(func() { dialPeripheral = old })
	dialPeripheral = func(context.Context, *bluetooth.Adapter, bluetooth.Address) (bluetooth.Device, error) {
		t.Error("dialled a cancelled context")
		return bluetooth.Device{}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := connectPeripheral(ctx, nil, bluetooth.Address{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
