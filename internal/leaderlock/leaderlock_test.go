package leaderlock

import "testing"

// LockID hands back exactly the pair the Elector locks, so a statement keyed by
// it guards on the lock actually held.
func TestLockIDIsTheConstructedPair(t *testing.T) {
	e := New(nil, SingletonCronClass, 7, "lockid", nil)
	if class, key := e.LockID(); class != SingletonCronClass || key != 7 {
		t.Fatalf("LockID = %d, %d; want %d, 7", class, key, SingletonCronClass)
	}
}
