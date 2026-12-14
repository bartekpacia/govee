//go:build linux

package main

import (
	"context"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"tinygo.org/x/bluetooth"
)

// abortPlatformConnect asks BlueZ to end an in-progress connection.
// Device1.Disconnect aborts a connection attempt, which is what makes
// Adapter.Connect return. The tinygo Linux Connect ignores context and
// ConnectionTimeout, and blocks until BlueZ finishes.
func abortPlatformConnect(addr bluetooth.Address) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	mac := addr.MAC.String()
	needle := "/dev_" + strings.ReplaceAll(mac, ":", "_")
	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	call := conn.Object("org.bluez", "/").CallWithContext(ctx,
		"org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0)
	if call.Err == nil && call.Store(&objects) == nil {
		for path, ifaces := range objects {
			if _, ok := ifaces["org.bluez.Device1"]; !ok {
				continue
			}
			if strings.HasSuffix(string(path), needle) {
				disconnectBluez(ctx, conn, path)
			}
		}
	}
	// The object is usually on hci0. Disconnect is harmless when it is not.
	disconnectBluez(ctx, conn, dbus.ObjectPath(bluezDevicePath("/org/bluez/hci0", mac)))
}

func disconnectBluez(ctx context.Context, conn *dbus.Conn, path dbus.ObjectPath) {
	_ = conn.Object("org.bluez", path).CallWithContext(ctx, "org.bluez.Device1.Disconnect", 0).Err
}
