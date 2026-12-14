package main

import (
	"context"
	"time"
)

// lampOutcome is the result of delivering one packet to one lamp.
type lampOutcome struct {
	lamp lamp
	err  error
}

// sendToLamps is sendAll. Tests replace it to cover lamp failures
// without a Bluetooth adapter.
var sendToLamps = sendAll

// deliver sends payload to every lamp.
// It holds radio for the whole send, so overlapping requests wait
// instead of using Bluetooth at the same time.
func deliver(ctx context.Context, timeout time.Duration, logf logFunc, lamps []lamp, payload []byte) ([]lampOutcome, error) {
	out := make([]lampOutcome, len(lamps))
	for i, l := range lamps {
		out[i] = lampOutcome{lamp: l}
	}
	radio.Lock()
	defer radio.Unlock()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	results, err := sendToLamps(ctx, lamps, payload, logf)
	if err != nil {
		return nil, err
	}
	for i, err := range results {
		out[i].err = err
	}
	return out, nil
}
