package main

import (
	"math"
	"time"
)

const (
	historyRetention = 7 * 24 * time.Hour
	fitHorizon       = 6 * time.Hour
	// The shortest supported poll interval is one minute.
	historyCapacity = int(historyRetention/time.Minute) + 1
)

type quotaSample struct {
	at        time.Time
	window    string
	remaining float64
}

type sampleHistory struct {
	samples []quotaSample
	head    int
	size    int
}

func (h *sampleHistory) append(sample quotaSample) {
	if len(h.samples) == 0 {
		h.samples = make([]quotaSample, historyCapacity)
	}
	for h.size > 0 && (h.size == len(h.samples) || sample.at.Sub(h.samples[h.head].at) > historyRetention) {
		h.samples[h.head] = quotaSample{}
		h.head = (h.head + 1) % len(h.samples)
		h.size--
	}
	h.samples[(h.head+h.size)%len(h.samples)] = sample
	h.size++
}

func (h *sampleHistory) fit(now time.Time, window string, remaining float64) (*float64, *time.Time) {
	var n, sumX, sumY, sumXX, sumXY float64
	for i := range h.size {
		sample := h.samples[(h.head+h.size-1-i)%len(h.samples)]
		// A change in the primary pool starts a new trend.
		if sample.window != window || now.Sub(sample.at) > fitHorizon {
			break
		}
		x, y := sample.at.Sub(now).Hours(), sample.remaining
		n++
		sumX += x
		sumY += y
		sumXX += x * x
		sumXY += x * y
	}
	variance := n*sumXX - sumX*sumX
	if n < 2 || variance <= 0 {
		return nil, nil
	}
	slope := (n*sumXY - sumX*sumY) / variance
	burn := 0.0
	if slope >= -1e-12 {
		return &burn, nil
	}
	burn = -slope
	hours := remaining / burn
	if math.IsInf(hours, 0) || hours >= float64(math.MaxInt64)/float64(time.Hour) {
		return &burn, nil
	}
	return &burn, utcTime(now.Add(time.Duration(hours * float64(time.Hour))))
}
