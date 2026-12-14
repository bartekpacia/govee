package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"tinygo.org/x/bluetooth"
)

var (
	serviceUUID = mustParseUUID("00010203-0405-0607-0809-0a0b0c0d1910")
	notifyUUID  = mustParseUUID("00010203-0405-0607-0809-0a0b0c0d2b10") // bulb -> us
	writeUUID   = mustParseUUID("00010203-0405-0607-0809-0a0b0c0d2b11") // us -> bulb
)

const (
	connectAttempts = 3
	replyTimeout    = 2 * time.Second
)

func mustParseUUID(s string) bluetooth.UUID {
	u, err := bluetooth.ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}

type logFunc func(format string, args ...any)

// sendAll sends payload to every lamp and returns one error (or nil) per lamp.
// It connects to all lamps first and then sends to them together,
// so that their changes happen at the same moment.
func sendAll(ctx context.Context, lamps []lamp, payload []byte, logf logFunc) ([]error, error) {
	sessions, results, err := connectAll(ctx, lamps, logf)
	if err != nil {
		return nil, err
	}
	defer closeAll(sessions)
	for i, err := range broadcast(ctx, sessions, payload) {
		if results[i] == nil {
			results[i] = err
		}
	}
	return results, nil
}

// connectAll opens a session to every lamp. sessions[i] is nil
// when lamps[i] could not be reached, and results[i] says why.
func connectAll(ctx context.Context, lamps []lamp, logf logFunc) (sessions []*session, results []error, err error) {
	adapter := bluetooth.DefaultAdapter
	if err := adapter.Enable(); err != nil {
		return nil, nil, fmt.Errorf("enable bluetooth adapter: %w", err)
	}

	found, err := scanFor(ctx, adapter, lamps)
	if err != nil {
		return nil, nil, fmt.Errorf("scan: %w", err)
	}

	sessions = make([]*session, len(lamps))
	results = make([]error, len(lamps))
	for i, l := range lamps {
		addr, ok := found[l.addr]
		if !ok {
			results[i] = errors.New("not found (out of range, or is a phone connected to it?)")
			continue
		}
		sessions[i], results[i] = openSession(ctx, adapter, addr, logf)
	}
	return sessions, results, nil
}

func closeAll(sessions []*session) {
	for _, s := range sessions {
		if s != nil {
			s.close()
		}
	}
}

// broadcast sends payload to all sessions at once and waits for their replies.
// It returns one error per session; nil sessions are skipped.
func broadcast(ctx context.Context, sessions []*session, payload []byte) []error {
	errs := make([]error, len(sessions))
	var wg sync.WaitGroup
	for i, s := range sessions {
		if s == nil {
			continue
		}
		wg.Go(func() {
			_, errs[i] = s.exchange(ctx, s.key, payload)
		})
	}
	wg.Wait()
	return errs
}

// scanFor scans until all lamps are seen or ctx is done.
func scanFor(ctx context.Context, adapter *bluetooth.Adapter, lamps []lamp) (map[string]bluetooth.Address, error) {
	found := make(map[string]bluetooth.Address)
	stop := context.AfterFunc(ctx, func() { adapter.StopScan() })
	defer stop()
	err := adapter.Scan(func(a *bluetooth.Adapter, r bluetooth.ScanResult) {
		addr := strings.ToUpper(r.Address.String())
		if !slices.ContainsFunc(lamps, func(l lamp) bool { return l.addr == addr }) {
			return
		}
		found[addr] = r.Address
		if len(found) == len(lamps) {
			a.StopScan()
		}
	})
	return found, err
}

type device struct {
	addr string
	name string
	rssi int16
}

// discover lists nearby Govee devices seen within d.
func discover(ctx context.Context, d time.Duration) ([]device, error) {
	adapter := bluetooth.DefaultAdapter
	if err := adapter.Enable(); err != nil {
		return nil, fmt.Errorf("enable bluetooth adapter: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { adapter.StopScan() })
	defer stop()

	seen := make(map[string]device)
	err := adapter.Scan(func(_ *bluetooth.Adapter, r bluetooth.ScanResult) {
		name := r.LocalName()
		if !isGovee(name) {
			return
		}
		addr := strings.ToUpper(r.Address.String())
		seen[addr] = device{addr: addr, name: name, rssi: r.RSSI}
	})
	if err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}
	devices := slices.Collect(maps.Values(seen))
	slices.SortFunc(devices, func(a, b device) int { return cmp.Compare(b.rssi, a.rssi) })
	return devices, nil
}

func isGovee(name string) bool {
	for _, prefix := range []string{"GVH", "Govee_", "ihoment_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// session is an open, handshaken connection to one lamp.
type session struct {
	device bluetooth.Device
	write  bluetooth.DeviceCharacteristic
	notify chan []byte
	key    []byte
	logf   logFunc
}

// maxConnectTimeout is the longest ConnectionTimeout the BLE stack can store.
// The unit is 625µs in a uint16, which overflows just past 41s and would
// become a few milliseconds.
const maxConnectTimeout = 40 * time.Second

// dialPeripheral and abortPeripheral are the platform connect and its cancel.
// Tests replace them. Production Connect does not take a context.
var dialPeripheral = func(ctx context.Context, adapter *bluetooth.Adapter, addr bluetooth.Address) (bluetooth.Device, error) {
	return adapter.Connect(addr, connectionParams(ctx))
}

var abortPeripheral = abortPlatformConnect

// connectionParams carries the context deadline into stacks that honor
// ConnectionTimeout (Darwin does; Linux ignores it and is cancelled
// through abortPeripheral instead).
func connectionParams(ctx context.Context) bluetooth.ConnectionParams {
	d := maxConnectTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain < d {
			d = remain
		}
	}
	if d < 625*time.Microsecond {
		d = 625 * time.Microsecond
	}
	return bluetooth.ConnectionParams{ConnectionTimeout: bluetooth.NewDuration(d)}
}

// connectPeripheral returns when the connection is up, the attempt fails,
// or ctx is cancelled. On cancel it asks the platform to abort, then waits
// for that attempt to finish before returning. Returning earlier would
// release the radio lock while BlueZ was still connecting.
func connectPeripheral(ctx context.Context, adapter *bluetooth.Adapter, addr bluetooth.Address) (bluetooth.Device, error) {
	if err := ctx.Err(); err != nil {
		return bluetooth.Device{}, err
	}
	type result struct {
		dev bluetooth.Device
		err error
	}
	done := make(chan result, 1)
	go func() {
		dev, err := dialPeripheral(ctx, adapter, addr)
		done <- result{dev, err}
	}()
	select {
	case res := <-done:
		if err := ctx.Err(); err != nil {
			if res.err == nil {
				res.dev.Disconnect()
			}
			return bluetooth.Device{}, err
		}
		return res.dev, res.err
	case <-ctx.Done():
		abortPeripheral(addr)
		res := <-done
		if res.err == nil {
			res.dev.Disconnect()
		}
		return bluetooth.Device{}, ctx.Err()
	}
}

// bluezDevicePath is the BlueZ object path of a device on an adapter.
func bluezDevicePath(adapter, mac string) string {
	return adapter + "/dev_" + strings.ReplaceAll(mac, ":", "_")
}

func openSession(ctx context.Context, adapter *bluetooth.Adapter, addr bluetooth.Address, logf logFunc) (*session, error) {
	var dev bluetooth.Device
	var err error
	for attempt := range connectAttempts {
		if attempt > 0 {
			logf("%s: connect failed (%v), retrying", addr, err)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		dev, err = connectPeripheral(ctx, adapter, addr)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	s := &session{device: dev, notify: make(chan []byte, 4), logf: logf}
	if err := s.setup(); err != nil {
		dev.Disconnect()
		return nil, err
	}
	if err := s.handshake(ctx); err != nil {
		dev.Disconnect()
		return nil, err
	}
	return s, nil
}

func (s *session) setup() error {
	services, err := s.device.DiscoverServices([]bluetooth.UUID{serviceUUID})
	if err != nil {
		return fmt.Errorf("discover service: %w", err)
	}
	if len(services) == 0 {
		return errors.New("Govee service not found")
	}
	chars, err := services[0].DiscoverCharacteristics([]bluetooth.UUID{notifyUUID, writeUUID})
	if err != nil {
		return fmt.Errorf("discover characteristics: %w", err)
	}
	var notify *bluetooth.DeviceCharacteristic
	for i, c := range chars {
		switch c.UUID() {
		case notifyUUID:
			notify = &chars[i]
		case writeUUID:
			s.write = c
		}
	}
	if notify == nil {
		return errors.New("notify characteristic not found")
	}
	return notify.EnableNotifications(func(b []byte) {
		select {
		case s.notify <- bytes.Clone(b):
		default: // nobody is waiting; drop it
		}
	})
}

func (s *session) handshake(ctx context.Context) error {
	reply, err := s.exchange(ctx, psk, handshakePacket(1))
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	s.key = bytes.Clone(reply[2:18])
	if _, err := s.exchange(ctx, psk, handshakePacket(2)); err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	return nil
}

// exchange sends one packet and waits for the reply, which must echo
// the packet's first two bytes. Bulbs also push status packets; those are ignored.
func (s *session) exchange(ctx context.Context, key, p []byte) ([]byte, error) {
	for {
		select {
		case <-s.notify:
		default:
			goto drained
		}
	}
drained:
	s.logf("%s: tx % x", s.device.Address, p)
	if _, err := s.write.WriteWithoutResponse(encrypt(key, p)); err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}
	deadline := time.After(replyTimeout)
	for {
		select {
		case b := <-s.notify:
			if len(b) != packetLen {
				return nil, fmt.Errorf("unexpected %d-byte reply", len(b))
			}
			reply := decrypt(key, b)
			s.logf("%s: rx % x", s.device.Address, reply)
			if reply[0] != p[0] || reply[1] != p[1] {
				continue
			}
			return reply, nil
		case <-deadline:
			return nil, errors.New("no reply from lamp")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *session) close() {
	s.device.Disconnect()
}
