package attest

import "time"

// SetClock lets tests verify certificates at a fixed instant.
func SetClock(v *Verifier, now func() time.Time) { v.now = now }
