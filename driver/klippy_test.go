package moonraker_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mjonuschat/prusa-driver-moonraker/driver"
	"github.com/mjonuschat/prusa-driver-moonraker/driver/moonrakersim"
	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

// A Klippy restart reports BUSY and resumes updates on the same session.
func TestAKlipperRestartKeepsTheSessionAndResumesUpdates(t *testing.T) {
	t.Parallel()

	machine := startMachine(t, moonrakersim.Options{})
	session := connect(t, machine)
	collect(t, session, map[string]string{"/state": `"IDLE"`})

	result, err := session.Do(t.Context(), connectorapi.Command{Verb: moonraker.VerbResetPrinter})
	require.NoError(t, err)
	require.True(t, result.OK)

	collect(t, session, map[string]string{"/state": `"BUSY"`})
	collect(t, session, map[string]string{"/state": `"IDLE"`})

	machine.Push(map[string]map[string]any{"gcode_move": {"speed_factor": 0.95}})
	collect(t, session, map[string]string{"/speed": `95`})
}

// A restart that Mainsail or the console starts reaches the driver only as the
// notification.
func TestAKlippyDisconnectNotificationReportsBusy(t *testing.T) {
	t.Parallel()

	machine := startMachine(t, moonrakersim.Options{})
	session := connect(t, machine)
	collect(t, session, map[string]string{"/state": `"IDLE"`})

	machine.NotifyRaw(`{"jsonrpc": "2.0", "method": "notify_klippy_disconnected"}`)

	collect(t, session, map[string]string{"/state": `"BUSY"`})
	collect(t, session, map[string]string{"/state": `"IDLE"`})
}
