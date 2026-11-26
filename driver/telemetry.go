package moonraker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/connectorapi"
)

// Where a Klipper reading lands in the addressable state tree. The paths are
// the ones the xBuddy dialect already writes, so one client reads a Prusa and a
// Voron with the same addresses.
//
// jobNamePath is the one path here the xBuddy dialect has no twin for. Klipper
// has the file's name and no job number, so the name goes under its own path
// and the id a host needs is derived; see prints.
const (
	statePath            = "/state"
	jobNamePath          = "/job/name"
	jobPathPath          = connectorapi.JobPathPath
	jobIDPath            = connectorapi.JobIDPath
	jobOutcomePath       = connectorapi.JobOutcomePath
	jobFilamentPath      = connectorapi.JobFilamentUsedPath
	jobTimePrintingPath  = connectorapi.JobTimePrintingPath
	jobProgressPath      = connectorapi.JobProgressPath
	jobTimeRemainingPath = connectorapi.JobTimeRemainingPath
	bedPath              = "/temperature/bed"
	bedTargetPath        = "/temperature/bed_target"
	speedPath            = "/speed"
	flowPath             = "/flow"
)

// jobOutcomes maps Klipper's own terminal words onto the closed set the host
// publishes. A word this map does not carry writes no outcome, and the host
// then publishes the print as unknown.
//
//nolint:gochecknoglobals // a lookup table, read-only after init.
var jobOutcomes = map[string]connectorapi.JobOutcome{
	"complete":  connectorapi.JobFinished,
	"cancelled": connectorapi.JobCancelled,
	"error":     connectorapi.JobFailed,
}

// klipperPrintingStates are Klipper's words for a print that is on the bed.
//
//nolint:gochecknoglobals // a fixed set, read-only after init.
var klipperPrintingStates = []string{"printing", "paused"}

// axisPaths is where the three axes of toolhead.position land, in the order
// Klipper reports them.
//
//nolint:gochecknoglobals // a fixed list, read-only after init.
var axisPaths = []string{"/axis/x", "/axis/y", "/axis/z"}

// stateWords maps Klipper's print_stats.state onto the words every other
// dialect here reports, so a client branches on one vocabulary.
//
// A word this map does not carry reaches the tree in upper case rather than
// being dropped. A Klipper fork that adds a state is then readable, which
// silence would not be.
//
//nolint:gochecknoglobals // a lookup table, read-only after init.
var stateWords = map[string]string{
	"standby":   "IDLE",
	"printing":  "PRINTING",
	"paused":    "PAUSED",
	"complete":  "FINISHED",
	"cancelled": "STOPPED",
	"error":     "ERROR",
}

// percent is the scale a Klipper fraction is reported on. Klipper counts
// progress and the two factors from zero to one, and every path above is a
// percentage, so the number is converted rather than passed through.
const percent = 100

// roundingUnit is how far a converted number is rounded, as the reciprocal of
// the step. Multiplying 0.213 by a hundred in binary floating point gives
// 21.299999999999997, and that is not a reading anybody wants to look at.
const roundingUnit = 100

// prints is what this driver has to remember to give a Klipper print an id.
//
// Klipper counts no jobs. The driver contract asks every driver that reports a
// print to report one at /job/id, because a host names the row and the events
// of a print by it, so this derives one from the file's name and the moment the
// print began. That moment is Klipper's eventtime minus the print's
// total_duration, rounded to a whole second, so a driver that reconnects
// mid-print derives the same id from a fresh reading. It is held for the life
// of the print.
//
// When either value is missing, or total_duration is null or negative, the
// moment falls back to the driver's own clock minus total_duration, rounded to
// the minute. That id can differ from the one a reconnect makes. A pause has
// not been measured: whether total_duration keeps counting through one is not
// known.
type prints struct {
	// id is the print on the bed now, empty when nothing is printing.
	id string
	// file is the name the id was derived from, so a machine that starts a
	// different file is a different print.
	file string
	// state is the last print state heard, because Moonraker sends only what
	// changed and a notification without one means it is unchanged.
	state string

	// estimate is the slicer's estimate, in seconds, for estimateFile. It is zero
	// until the machine has answered the metadata call, and stays zero when the
	// file carries none. requested is the file that call was made for, so one
	// file is asked for once.
	estimate           float64
	estimateFile       string
	requested          string
	estimateGeneration uint64

	// progress and duration are the last display_status.progress and
	// print_duration heard, for the same reason as state.
	progress      float64
	progressKnown bool
	duration      float64
	durationKnown bool
	// remaining is the last /job/time_remaining written, valid when
	// remainingKnown is true.
	remaining      int64
	remainingKnown bool
}

// wantEstimate is the file whose estimate has not been asked for yet, once.
func (p *prints) wantEstimate() (string, bool) {
	if p.id == "" || p.file == "" || p.requested == p.file {
		return "", false
	}

	p.requested = p.file

	return p.file, true
}

// appendRemaining writes how long the print has left, in whole seconds, when it
// changes. It is the slicer's estimate scaled by how much is left to print.
// display_status.progress is the slicer's own M73 figure, so it follows the
// estimate's time weighting. Without a progress reading the estimate less the
// time printed stands in. Nothing is written until the estimate for this file
// is known, and not once the print is off the bed.
func (p *prints) appendRemaining(
	out []connectorapi.StatePatch, progress, duration json.RawMessage,
) []connectorapi.StatePatch {
	if json.Unmarshal(progress, &p.progress) == nil {
		p.progressKnown = true
	}

	if json.Unmarshal(duration, &p.duration) == nil {
		p.durationKnown = true
	}

	if !slices.Contains(klipperPrintingStates, p.state) || p.estimateFile != p.file || p.estimate <= 0 {
		return out
	}
	if !p.progressKnown && !p.durationKnown {
		return out
	}

	left := p.estimate - p.duration
	if p.progressKnown {
		left = p.estimate * (1 - p.progress)
	}

	seconds := int64(math.Round(max(left, 0)))
	if p.remainingKnown && seconds == p.remaining {
		return out
	}

	p.remaining, p.remainingKnown = seconds, true

	return append(out, connectorapi.StatePatch{
		Path: jobTimeRemainingPath, Value: json.RawMessage(strconv.FormatInt(seconds, 10)),
	})
}

// jobStartRounding is how coarsely a derived start is rounded. See prints.
const jobStartRounding = time.Minute

// reader is what this driver remembers between two readings of one machine.
// Moonraker sends only what changed, so a reading alone does not say which
// print is on the bed or which head is printing.
type reader struct {
	prints  prints
	heads   heads
	machine machineState
	gauges  gauges
	objects objectBook
}

// patchesFrom turns one reading of the Klipper objects into patches, in a fixed
// order so that two runs of one frame produce the same sequence.
//
// A field the machine did not report produces no patch. Moonraker sends only
// what changed, so a frame carrying one temperature must not blank the rest of
// the tree.
func (r *reader) patchesFrom(status map[string]json.RawMessage, eventTime float64, now time.Time,
) []connectorapi.StatePatch {
	p := &r.prints
	objects := objectFields(status)

	var out []connectorapi.StatePatch

	stats := objects[objectPrintStats]
	out = r.machine.appendState(out, stats["state"], objects[objectWebhooks]["state"])

	// Klipper reports print_stats whether a print is on the bed or not: an idle
	// machine sends state "standby", an empty filename and a print_duration of
	// zero. Those are not a print. The other print paths are written only for a
	// reading that names one, because the host names a print's row and its
	// events by /job/id, and a /job/name with no id beside it is a print the
	// host cannot name.
	//
	// The id before the call is read as well as the one after it, so the
	// reading that ends a print writes the name and the duration beside the
	// outcome. That reading is the last one about a print appendJob has just
	// taken off the bed.
	before := p.id
	out = p.appendJob(out, stats, eventTime, now)

	if before != "" || p.id != "" {
		out = appendVerbatim(out, stats["filename"], jobNamePath)
		// The host names a print from /job/path and shows the last segment of
		// it. It is storage-prefixed like every path List returns, because the
		// host fetches the print's thumbnail through it.
		if p.file != "" {
			out = appendText(out, jobPathPath, gcodesRoot+"/"+p.file)
		}
		out = appendVerbatim(out, stats["print_duration"], jobTimePrintingPath)
		out = appendVerbatim(out, stats["filament_used"], jobFilamentPath)
		out = appendScaled(out, objects[objectDisplayStatus]["progress"], jobProgressPath)
		out = p.appendRemaining(out, objects[objectDisplayStatus]["progress"], stats["print_duration"])
	}

	out = r.objects.appendObjects(out, objects[objectExcludeObject])

	out = r.heads.appendReadings(out, objects)

	out = r.gauges.appendReadings(out, objects, r.heads.activeFrom(objects), p.id != "", p.state)

	bed := objects[objectHeaterBed]
	out = appendVerbatim(out, bed["temperature"], bedPath)
	out = appendVerbatim(out, bed["target"], bedTargetPath)

	out = appendPosition(out, objects[objectToolhead]["position"])

	move := objects[objectGcodeMove]
	out = appendScaled(out, move["speed_factor"], speedPath)
	out = appendScaled(out, move["extrude_factor"], flowPath)

	return out
}

// appendJob gives the print an id and, when it ends, an outcome.
//
// The id is minted once, on the first reading that says a file is printing, and
// held until the machine prints something else. Moonraker sends only what
// changed, so a notification that omits the state or the file means it is
// unchanged, and the remembered value stands in for it.
func (p *prints) appendJob(
	out []connectorapi.StatePatch, stats map[string]json.RawMessage, eventTime float64, now time.Time,
) []connectorapi.StatePatch {
	state, file := klipperText(stats["state"]), klipperText(stats["filename"])

	if state == "" && file == "" {
		return out
	}

	// A different file while the remembered state is printing is a new print.
	// The old one gets no outcome: the machine has not said how it ended.
	changed := file != "" && file != p.file && slices.Contains(klipperPrintingStates, p.state)

	if state == "" {
		state = p.state
	}

	if file == "" {
		file = p.file
	}

	previous := p.state
	p.state, p.file = state, file

	if !slices.Contains(klipperPrintingStates, state) {
		if p.id == "" {
			return out
		}

		outcome, ended := jobOutcomes[state]
		if !ended && state == klipperStandby && slices.Contains(klipperPrintingStates, previous) {
			// Reset straight to standby: see machineState.noteEnd.
			outcome, ended = jobOutcomes["cancelled"], true
		}

		if ended {
			out = appendText(out, jobOutcomePath, outcome)
		}

		// The print is off the bed, so the next one is a different print even
		// when it is the same file. The id stays in the host's tree, which is
		// what keeps the row named while the machine tidies up. The file stays
		// here, because a reprint of it sends no filename.
		p.id = ""

		return out
	}

	if file == "" {
		return out
	}

	if p.id == "" || changed {
		p.id = derivedJobID(file, jobStart(stats, eventTime, now))
		if p.remainingKnown {
			out = append(out, connectorapi.StatePatch{Path: jobTimeRemainingPath, Value: json.RawMessage("null")})
		}
		// The last print's progress and remaining time are not this one's.
		p.progressKnown, p.durationKnown, p.remainingKnown = false, false, false
	}

	return appendText(out, jobIDPath, p.id)
}

// jobStart is when this print began, as text that names the start. With
// Klipper's clock and the machine's count of the print's age it is the
// klipper: second the print began at, which a reconnect reads the same. Without
// either it is the wall: minute by the driver's clock, and the prefixes keep
// the two from colliding.
func jobStart(stats map[string]json.RawMessage, eventTime float64, now time.Time) string {
	var running float64

	var reported *float64

	known := json.Unmarshal(stats["total_duration"], &reported) == nil && reported != nil && *reported >= 0
	if known {
		running = *reported
	}

	if eventTime > 0 && known {
		return "klipper:" + strconv.FormatInt(int64(math.Round(eventTime-running)), 10)
	}

	return "wall:" + now.Add(-time.Duration(running*float64(time.Second))).
		Truncate(jobStartRounding).UTC().Format(time.RFC3339)
}

// derivedJobID is the id this driver gives a print the machine did not number:
// the file and the moment the print began, as the hex of their digest.
//
// A digest rather than the two values joined, because a file name is whatever
// somebody called the file and an id travels in a URL, in a cursor and in an
// event.
func derivedJobID(file, start string) string {
	sum := sha256.Sum256([]byte(file + "\x00" + start))

	return hex.EncodeToString(sum[:jobIDBytes])
}

// jobIDBytes is how much of the digest the id carries. Sixteen bytes is what a
// UUID is, and the space it names is far past the prints one machine makes.
const jobIDBytes = 16

// klipperText reads a reported value as text, and answers empty for anything
// else.
func klipperText(raw json.RawMessage) string {
	var text string
	if len(raw) == 0 || json.Unmarshal(raw, &text) != nil {
		return ""
	}

	return text
}

// appendText writes one string value at a path.
func appendText(out []connectorapi.StatePatch, path, value string) []connectorapi.StatePatch {
	encoded, err := json.Marshal(value)
	if err != nil {
		return out
	}

	return append(out, connectorapi.StatePatch{Path: path, Value: encoded})
}

// objectFields reads each object's fields without reading their values, so a
// value this dialect passes through reaches the host as the machine encoded it.
// An object whose body is not an object at all is skipped.
func objectFields(status map[string]json.RawMessage) map[string]map[string]json.RawMessage {
	out := make(map[string]map[string]json.RawMessage, len(status))

	for object, raw := range status {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}

		out[object] = fields
	}

	return out
}

// machineState is the last print_stats.state and webhooks.state heard.
// Moonraker sends only what changed, and print_stats stays "standby" after an
// M112 on an idle machine, so the state word needs both.
type machineState struct {
	print, hook string
	// held is the end word of the last print, kept while Klipper reports
	// standby. A cancel macro that ends in SDCARD_RESET_FILE takes print_stats
	// from cancelled straight to standby, and the machine would
	// then read as idle with no sign that a print just ended. It is empty until a
	// print ends, and a new print, a shutdown or a reconnect clears it.
	held string
}

// appendState maps Klipper's own state words onto the one every dialect here
// reports. It writes /state only when this call supplied a non-empty value. A
// webhooks state of "startup" is BUSY, which is Klipper starting after a
// restart and not a fault; any other state but "ready" is ERROR. Otherwise the
// print state is mapped, and nothing is written while none has been heard.
func (m *machineState) appendState(
	out []connectorapi.StatePatch, printState, hookState json.RawMessage,
) []connectorapi.StatePatch {
	heard := false

	if value := klipperText(printState); value != "" {
		previous := m.print
		m.print, heard = value, true
		m.noteEnd(previous)
	}

	if value := klipperText(hookState); value != "" {
		m.hook, heard = value, true
	}

	if !heard {
		return out
	}

	var word string

	switch {
	case m.hook == klipperStartup:
		word = string(stateBusy)
	case m.hook != "" && m.hook != "ready":
		word = "ERROR"
		m.held = ""
	case m.print == "":
		return out
	default:
		var known bool

		word, known = stateWords[m.print]
		if !known {
			word = strings.ToUpper(m.print)
		}

		if m.print == klipperStandby && m.held != "" {
			word = m.held
		}
	}

	encoded, err := json.Marshal(word)
	if err != nil {
		return out
	}

	return append(out, connectorapi.StatePatch{Path: statePath, Value: encoded})
}

// release ends the hold on the last print's end word, because the operator
// cleared it. When Klipper is already in standby, nothing else will say so, so
// it returns the idle word. While Klipper still reports the end of the print,
// the standby that follows is read as idle without it.
func (m *machineState) release(out []connectorapi.StatePatch) []connectorapi.StatePatch {
	if m.held == "" {
		return out
	}

	m.held = ""

	if m.print != klipperStandby || (m.hook != "" && m.hook != "ready") {
		return out
	}

	encoded, err := json.Marshal(stateWords[klipperStandby])
	if err != nil {
		return out
	}

	return append(out, connectorapi.StatePatch{Path: statePath, Value: encoded})
}

// klipperStandby is print_stats.state when no print is loaded.
const klipperStandby = "standby"

// klipperStartup is webhooks.state while Klipper is starting, as it is for a
// few seconds after every RESTART and FIRMWARE_RESTART.
const klipperStartup = "startup"

// noteEnd updates the held end word for the print state just heard, given the
// one before it. A print error is not held: ERROR refuses start_print, so
// holding it would lock the machine out until the driver reconnected.
//
// A print that goes from printing or paused straight to standby was reset. A
// finish passes through complete and a failure through error, so this is a
// cancel whose cancelled state was never sampled: a cancel macro that runs
// SDCARD_RESET_FILE in the same script moves Klipper on faster than Moonraker
// samples it, about every 250 ms.
func (m *machineState) noteEnd(previous string) {
	switch m.print {
	case "complete", "cancelled":
		m.held = stateWords[m.print]
	case klipperStandby:
		if slices.Contains(klipperPrintingStates, previous) {
			m.held = stateWords["cancelled"]
		}
	default:
		m.held = ""
	}
}

// appendVerbatim passes a value on exactly as the machine encoded it. A driver
// that re-encodes a number changes it.
func appendVerbatim(
	out []connectorapi.StatePatch, raw json.RawMessage, path string,
) []connectorapi.StatePatch {
	if len(raw) == 0 {
		return out
	}

	return append(out, connectorapi.StatePatch{Path: path, Value: raw})
}

// appendScaled converts a Klipper fraction to the percentage its path carries.
func appendScaled(
	out []connectorapi.StatePatch, raw json.RawMessage, path string,
) []connectorapi.StatePatch {
	if len(raw) == 0 {
		return out
	}

	var fraction float64
	if json.Unmarshal(raw, &fraction) != nil {
		return out
	}

	rounded := math.Round(fraction*percent*roundingUnit) / roundingUnit
	encoded := strconv.FormatFloat(rounded, 'f', -1, 64)

	return append(out, connectorapi.StatePatch{Path: path, Value: json.RawMessage(encoded)})
}

// appendPosition writes the three axes Klipper reports as one array. The fourth
// element is the extruder's own position, which is not an axis a client shows.
func appendPosition(
	out []connectorapi.StatePatch, raw json.RawMessage,
) []connectorapi.StatePatch {
	if len(raw) == 0 {
		return out
	}

	var position []json.RawMessage
	if json.Unmarshal(raw, &position) != nil {
		return out
	}

	for index, path := range axisPaths {
		if index >= len(position) {
			break
		}

		out = append(out, connectorapi.StatePatch{Path: path, Value: position[index]})
	}

	return out
}
