// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package auth

import "testing"

// An address is under the lock only while an attempt of its own for that
// account stands against it, and a right password takes the attempt back.
func TestTheLockIsHeldAgainstTheAddressesThatEarnedIt(t *testing.T) {
	h := &Handler{}
	if !h.chargeAddress("u1", "203.0.113.5") {
		t.Fatal("an address that never failed is under the lock")
	}

	if h.chargeAddress("u1", "203.0.113.5") {
		t.Error("the address that failed is not under the lock")
	}

	if !h.chargeAddress("u1", "198.51.100.7") {
		t.Error("another address is under a lock it did not earn")
	}

	if !h.chargeAddress("u2", "203.0.113.5") {
		t.Error("the same address is under a lock for another account")
	}

	h.refundAddress("u1", "203.0.113.5")
	if !h.chargeAddress("u1", "203.0.113.5") {
		t.Error("an address is under the lock after its attempt was taken back")
	}
}

// An IPv6 subscriber is one address however it rotates through its
// /64, and a locked account admits only so many fresh addresses per
// window.
func TestTheLockCannotBeWalkedPastByRotatingAddresses(t *testing.T) {
	h := &Handler{}
	h.chargeAddress("u1", "2001:db8:1:2::1")
	if h.chargeAddress("u1", "2001:db8:1:2:ffff::9") {
		t.Error("another address in the same /64 is not under the lock")
	}

	if !h.chargeAddress("u1", "2001:db8:1:3::1") {
		t.Error("the next /64 is under a lock it did not earn")
	}

	for i := range loginMaxFailures {
		if !h.admitWhileLocked("u1") {
			t.Fatalf("fresh address %d refused inside the allowance", i+1)
		}
	}

	if h.admitWhileLocked("u1") {
		t.Error("a locked account admitted more fresh addresses than its allowance")
	}

	if !h.admitWhileLocked("u2") {
		t.Error("one account's allowance was spent by another's")
	}
}

// The mail budgets judge an address the way the lock does: one IPv6
// subscriber spends one budget however it rotates through its /64, and
// the account's own ceiling holds over every address.
func TestTheMailBudgetJudgesIPv6ByItsSlash64(t *testing.T) {
	spent := []string{"2001:db8:1:2::1", "2001:db8:1:2::2", "2001:db8:1:2:ffff::3"}
	if !budgetSpent(spent, "2001:db8:1:2::99", 3, 15) {
		t.Error("a fresh address in the same /64 was given a budget of its own")
	}

	if budgetSpent(spent, "2001:db8:1:3::1", 3, 15) {
		t.Error("the next /64 was charged for another's requests")
	}

	if budgetSpent([]string{"203.0.113.5", "203.0.113.5"}, "203.0.113.5", 3, 15) {
		t.Error("an address under its budget was refused")
	}

	if !budgetSpent(spent, "198.51.100.7", 3, 3) {
		t.Error("the account ceiling did not hold for a fresh address")
	}
}
