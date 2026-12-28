//go:build windows

package main

import (
	"errors"
	"testing"
	"time"
)

func TestSecondInstanceIsRefused(t *testing.T) {
	release, err := claimInstance(false)
	if errors.Is(err, errAlreadyRunning) {
		t.Skip("a spareglass host is running on this computer")
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claimInstance(false); !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("second claim: err = %v, want errAlreadyRunning", err)
	}
	release()
	again, err := claimInstance(false)
	if err != nil {
		t.Fatalf("claim after release: %v", err)
	}
	again()
}

func TestClaimAfterAnUpdateWaitsForTheOldHost(t *testing.T) {
	old, err := claimInstance(false)
	if errors.Is(err, errAlreadyRunning) {
		t.Skip("a spareglass host is running on this computer")
	}
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(time.Second)
		old() // the old host exits
	}()
	again, err := claimInstance(true)
	if err != nil {
		t.Fatalf("claim after an update: %v", err)
	}
	again()
}
