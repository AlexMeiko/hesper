package driver_test

import (
	"errors"
	"testing"

	"hesper/internal/driver"
)

// The diagnostic text tells the before-DROP schema outcomes (missing, moved during locking: no DROP sent) apart
// from the after-DROP one (the step rolled back), matching the service messages and the design document.
func TestGuardedDropErrorDistinguishesSchemaOutcomesByPhase(t *testing.T) {
	for _, tc := range []struct {
		err  *driver.GuardedDropError
		want string
	}{
		{&driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, SchemaMissing: true},
			"guarded drop: the target schema did not exist before the DROP"},
		{&driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, SchemaChanged: true},
			"guarded drop: the schema name moved during locking, before the DROP"},
		{&driver.GuardedDropError{Phase: driver.GuardedDropAfterDrop, SchemaChanged: true},
			"guarded drop: the schema name was moved to another schema during the DROP"},
		{&driver.GuardedDropError{Phase: driver.GuardedDropBeforeDrop, Err: errors.New("conn reset")},
			"conn reset"},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("Error() = %q, want %q", got, tc.want)
		}
	}
}
