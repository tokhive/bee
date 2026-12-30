package beewire

// ControlsHeader lists, on a Bee's connection request, the control streams the
// Bee serves. Hive opens no control stream a Bee did not name: an older Bee
// takes every stream for an upstream connection, and would refuse and report
// one without a host as a target outside its allowlist.
const ControlsHeader = "X-Bee-Controls"

// ControlCapabilities asks the Bee to observe and report one platform's
// capabilities now rather than at its next interval. Hive asks when it holds
// an account out until a newer observation arrives, as it does once an
// upstream quota refusal's cooldown has run, and a request is waiting for it.
const ControlCapabilities = "capabilities"

// ControlEgress is not a control stream: a Bee that runs the residential role
// names it on the same header, so Hive offers that device as an egress seller
// and never sends a lease to a Bee that would refuse it. Older Bees omit it
// and are simply not offered, which keeps a mixed fleet working.
const ControlEgress = "egress"

// ControlDrain names that the Bee reports when it stops and resumes taking
// work through PUT /api/bee/drain. An older Bee omits it; Hive treats a Bee
// without it as never draining, which is what its close codes say anyway.
const ControlDrain = "drain"

// DrainHeader, on a Bee's connection request, says the Bee is draining at the
// moment it connects, so a reconnect while draining never looks like fresh
// supply. Its presence is the boolean; an older Hive ignores it.
const DrainHeader = "X-Bee-Draining"

// DrainSeqHeader carries the drain state's sequence on a connection request,
// paired with DrainHeader. Hive ignores a report older than the sequence it
// already holds, so a delayed PUT cannot undo a later transition.
const DrainSeqHeader = "X-Bee-Drain-Seq"

// DrainRunHeader identifies the Bee process whose drain state a connection
// request carries. Hive ignores a report from another run, so a delayed PUT
// cannot cross a restart where the sequence starts over.
const DrainRunHeader = "X-Bee-Drain-Run"

// DrainPath is where a Bee tells Hive whether it takes new work.
const DrainPath = "/api/bee/drain"

// DrainState is the body of PUT /api/bee/drain, and the header values of a
// connection request. Seq orders reports within one Run; older Bees omit both
// and then always apply.
type DrainState struct {
	Draining bool   `json:"draining"`
	Seq      uint64 `json:"seq,omitempty"`
	Run      string `json:"run,omitempty"`
}

// Control is the open metadata of a control stream, which Hive closes as soon
// as it is open; an upstream stream's metadata names a host instead.
type Control struct {
	Control  string `json:"control"`
	Platform string `json:"platform"`
}
