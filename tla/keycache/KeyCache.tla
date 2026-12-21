------------------------------ MODULE KeyCache ------------------------------
EXTENDS Naturals, FiniteSets, TLC

\* Lock-grain formal model of app/keycache's single-mutex slot state machine.
\* Every atomic action corresponds to a single c.mu critical section or an
\* out-of-lock I/O step (LoadFunc, Close, TryClose, Section fn, Lease held).

CONSTANTS
    Keys,
    Acquirers,
    ArgAcquirers,
    Evicters,
    Sections,
    ExclusiveSecs,
    IfAbsentSecs,
    IfIdleSecs,
    TryIfIdleSecs,
    MaxVals,
    EnableGC,
    EnableCacheClose,
    BugDeclineResurrectsOnClosed,
    BugIgnorePinsOnEvict,
    BugBoolPreempted,
    BugRevertDrainIgnored

ASSUME
    /\ ArgAcquirers \subseteq Acquirers
    /\ ExclusiveSecs \subseteq Sections
    /\ IfAbsentSecs \subseteq Sections
    /\ IfIdleSecs \subseteq Sections
    /\ TryIfIdleSecs \subseteq Sections
    /\ ExclusiveSecs \cup IfAbsentSecs \cup IfIdleSecs \cup TryIfIdleSecs = Sections
    /\ ExclusiveSecs \cap IfAbsentSecs = {}
    /\ ExclusiveSecs \cap IfIdleSecs = {}
    /\ ExclusiveSecs \cap TryIfIdleSecs = {}
    /\ IfAbsentSecs \cap IfIdleSecs = {}
    /\ IfAbsentSecs \cap TryIfIdleSecs = {}
    /\ IfIdleSecs \cap TryIfIdleSecs = {}
    /\ MaxVals \in Nat /\ MaxVals >= 1

VARIABLES
    \* Cache-wide state under c.mu
    cacheClosed,
    nextVal,
    nextGen,

    \* Per-key slot state under c.mu
    slotState,       \* [Keys -> {"Absent","Loading","Active","Draining","TryingClose","Closing","Held"}]
    slotGen,         \* [Keys -> Nat]
    slotVal,         \* [Keys -> 0..MaxVals]
    pins,            \* [Keys -> Nat]
    loadWaiters,     \* [Keys -> Nat]
    loadCancelled,   \* [Keys -> BOOLEAN]
    loadHasArg,      \* [Keys -> BOOLEAN]
    loadOutcome,     \* [Keys -> {"None","Ok","Err","Closed"}]
    preempters,      \* [Keys -> Nat]
    heldTaken,       \* [Keys -> BOOLEAN]
    evicters,        \* [Keys -> Nat]
    forfeited,       \* [Keys -> BOOLEAN]

    \* Background load worker per key (runs outside c.mu)
    loadWorkerPc,    \* [Keys -> {"Idle","Running","ClosingLate"}]
    loadWorkerGen,   \* [Keys -> Nat]
    loadWorkerVal,   \* [Keys -> 0..MaxVals]

    \* Acquirer actors
    acqPc,           \* [Acquirers -> {"Start","WaitLoad","WaitPhase","Holding","ClosingForfeited","Done"}]
    acqKey,          \* [Acquirers -> Keys]
    acqGen,          \* [Acquirers -> Nat]
    acqLeaseVal,     \* [Acquirers -> 0..MaxVals]
    acqRetriedArg,   \* [Acquirers -> BOOLEAN]
    acqCloseVal,     \* [Acquirers -> 0..MaxVals]

    \* Evicter actors
    evPc,            \* [Evicters -> {"Start","WaitLoad","WaitDrain","WaitPhase","ClosingVal","Done"}]
    evKey,           \* [Evicters -> Keys]
    evGen,           \* [Evicters -> Nat]
    evCloseVal,      \* [Evicters -> 0..MaxVals]

    \* Section actors
    secPc,           \* [Sections -> {"Start","WaitLoad","WaitDrain","WaitPhase","ClosingVal","InFn","Done"}]
    secKey,          \* [Sections -> Keys]
    secGen,          \* [Sections -> Nat]
    secHasPreempt,   \* [Sections -> BOOLEAN]
    secCloseVal,     \* [Sections -> 0..MaxVals]

    \* GC actor (at most one concurrent GC TryClose pass)
    gcPc,            \* {"Idle","TryClosing","EscalatingClose","Done"}
    gcKey,           \* Keys
    gcGen,           \* Nat
    gcVal,           \* 0..MaxVals

    \* Cache.Close actor
    closePc,         \* {"Idle","Running","WaitDrain","WaitPhase","ClosingVal","Done"}
    closePending,    \* SUBSET Keys (keys remaining to process)
    closeCurKey,     \* Keys
    closeCurGen,     \* Nat
    closeCurVal,     \* 0..MaxVals
    closeTimedOut,   \* BOOLEAN (shared close deadline expired)

    \* Ghost/history variables for invariants
    valState,        \* [1..MaxVals -> {"Unalloc","InLoad","Published","Closing","Closed"}]
    closeCount,      \* [1..MaxVals -> Nat]
    fnEnteredAfterClose \* BOOLEAN (ghost flag set if any Section enters InFn after cacheClosed)

cacheVars == <<cacheClosed, nextVal, nextGen>>
slotVars  == <<slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
               loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited>>
loadVars  == <<loadWorkerPc, loadWorkerGen, loadWorkerVal>>
acqVars   == <<acqPc, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal>>
evVars    == <<evPc, evKey, evGen, evCloseVal>>
secVars   == <<secPc, secKey, secGen, secHasPreempt, secCloseVal>>
gcVars    == <<gcPc, gcKey, gcGen, gcVal>>
closeVars == <<closePc, closePending, closeCurKey, closeCurGen, closeCurVal, closeTimedOut>>
ghostVars == <<valState, closeCount, fnEnteredAfterClose>>

vars == <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars, closeVars, ghostVars>>

\* Helper: pick an arbitrary key for unused scalar fields
AnyKey == CHOOSE k \in Keys : TRUE

SecModeOf(s) ==
    IF s \in ExclusiveSecs THEN "Exclusive"
    ELSE IF s \in IfAbsentSecs THEN "IfAbsent"
    ELSE IF s \in IfIdleSecs THEN "IfIdle"
    ELSE "TryIfIdle"

\* Clear slot k to Absent under c.mu (models delete(c.slots, k), so slotGen[k] = 0)
ClearSlot(k) ==
    /\ slotState'     = [slotState     EXCEPT ![k] = "Absent"]
    /\ slotGen'       = [slotGen       EXCEPT ![k] = 0]
    /\ slotVal'       = [slotVal       EXCEPT ![k] = 0]
    /\ pins'          = [pins          EXCEPT ![k] = 0]
    /\ loadWaiters'   = [loadWaiters   EXCEPT ![k] = 0]
    /\ loadCancelled' = [loadCancelled EXCEPT ![k] = FALSE]
    /\ loadHasArg'    = [loadHasArg    EXCEPT ![k] = FALSE]
    /\ preempters'    = [preempters    EXCEPT ![k] = 0]
    /\ heldTaken'     = [heldTaken     EXCEPT ![k] = FALSE]
    /\ evicters'      = [evicters      EXCEPT ![k] = 0]
    /\ forfeited'     = [forfeited     EXCEPT ![k] = FALSE]

\* Transition slot k in-place to unclaimed Held under c.mu (for queued preempters)
HandOffToHeld(k) ==
    /\ slotState'     = [slotState     EXCEPT ![k] = "Held"]
    /\ slotVal'       = [slotVal       EXCEPT ![k] = 0]
    /\ pins'          = [pins          EXCEPT ![k] = 0]
    /\ loadWaiters'   = [loadWaiters   EXCEPT ![k] = 0]
    /\ loadCancelled' = [loadCancelled EXCEPT ![k] = FALSE]
    /\ loadHasArg'    = [loadHasArg    EXCEPT ![k] = FALSE]
    /\ heldTaken'     = [heldTaken     EXCEPT ![k] = FALSE]
    /\ evicters'      = [evicters      EXCEPT ![k] = 0]
    /\ forfeited'     = [forfeited     EXCEPT ![k] = FALSE]
    /\ UNCHANGED <<slotGen, preempters>>

\* Finalize a Closing slot k under c.mu after v.Close() finished outside c.mu
FinishCloseSlot(k, v) ==
    /\ valState'   = [valState   EXCEPT ![v] = "Closed"]
    /\ closeCount' = [closeCount EXCEPT ![v] = @ + 1]
    /\ IF ~cacheClosed /\ preempters[k] > 0
       THEN HandOffToHeld(k)
       ELSE ClearSlot(k)

Init ==
    /\ cacheClosed = FALSE
    /\ nextVal = 1
    /\ nextGen = 1
    /\ slotState     = [k \in Keys |-> "Absent"]
    /\ slotGen       = [k \in Keys |-> 0]
    /\ slotVal       = [k \in Keys |-> 0]
    /\ pins          = [k \in Keys |-> 0]
    /\ loadWaiters   = [k \in Keys |-> 0]
    /\ loadCancelled = [k \in Keys |-> FALSE]
    /\ loadHasArg    = [k \in Keys |-> FALSE]
    /\ loadOutcome   = [k \in Keys |-> "None"]
    /\ preempters    = [k \in Keys |-> 0]
    /\ heldTaken     = [k \in Keys |-> FALSE]
    /\ evicters      = [k \in Keys |-> 0]
    /\ forfeited     = [k \in Keys |-> FALSE]
    /\ loadWorkerPc  = [k \in Keys |-> "Idle"]
    /\ loadWorkerGen = [k \in Keys |-> 0]
    /\ loadWorkerVal = [k \in Keys |-> 0]
    /\ acqPc         = [a \in Acquirers |-> "Start"]
    /\ acqKey        = [a \in Acquirers |-> AnyKey]
    /\ acqGen        = [a \in Acquirers |-> 0]
    /\ acqLeaseVal   = [a \in Acquirers |-> 0]
    /\ acqRetriedArg = [a \in Acquirers |-> FALSE]
    /\ acqCloseVal   = [a \in Acquirers |-> 0]
    /\ evPc          = [e \in Evicters |-> "Start"]
    /\ evKey         = [e \in Evicters |-> AnyKey]
    /\ evGen         = [e \in Evicters |-> 0]
    /\ evCloseVal    = [e \in Evicters |-> 0]
    /\ secPc         = [s \in Sections |-> "Start"]
    /\ secKey        = [s \in Sections |-> AnyKey]
    /\ secGen        = [s \in Sections |-> 0]
    /\ secHasPreempt = [s \in Sections |-> FALSE]
    /\ secCloseVal   = [s \in Sections |-> 0]
    /\ gcPc          = IF EnableGC THEN "Idle" ELSE "Done"
    /\ gcKey         = AnyKey
    /\ gcGen         = 0
    /\ gcVal         = 0
    /\ closePc       = IF EnableCacheClose THEN "Idle" ELSE "Done"
    /\ closePending  = {}
    /\ closeCurKey   = AnyKey
    /\ closeCurGen   = 0
    /\ closeCurVal   = 0
    /\ closeTimedOut = FALSE
    /\ valState      = [v \in 1..MaxVals |-> "Unalloc"]
    /\ closeCount    = [v \in 1..MaxVals |-> 0]
    /\ fnEnteredAfterClose = FALSE

\* ============================================================================
\* 1. ACQUIRER ACTIONS (Acquire / AcquireWith / Lease.Release)
\* ============================================================================

AcqEnter(a, k) ==
    /\ acqPc[a] = "Start"
    /\ acqKey' = [acqKey EXCEPT ![a] = k]
    /\ IF cacheClosed THEN
          /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>
       ELSE CASE slotState[k] = "Active" ->
          \* Atomic pin on Active value under c.mu
          /\ pins'        = [pins        EXCEPT ![k] = @ + 1]
          /\ acqGen'      = [acqGen      EXCEPT ![a] = slotGen[k]]
          /\ acqLeaseVal' = [acqLeaseVal EXCEPT ![a] = slotVal[k]]
          /\ acqPc'       = [acqPc       EXCEPT ![a] = "Holding"]
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqRetriedArg, acqCloseVal, evVars, secVars, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Absent" ->
          \* Start cache-owned load if worker idle and value budget permits
          /\ loadWorkerPc[k] = "Idle"
          /\ nextVal <= MaxVals
          /\ slotState'     = [slotState     EXCEPT ![k] = "Loading"]
          /\ slotGen'       = [slotGen       EXCEPT ![k] = nextGen]
          /\ nextGen'       = nextGen + 1
          /\ slotVal'       = [slotVal       EXCEPT ![k] = 0]
          /\ pins'          = [pins          EXCEPT ![k] = 0]
          /\ loadWaiters'   = [loadWaiters   EXCEPT ![k] = 1]
          /\ loadCancelled' = [loadCancelled EXCEPT ![k] = FALSE]
          /\ loadHasArg'    = [loadHasArg    EXCEPT ![k] = (a \in ArgAcquirers)]
          /\ loadOutcome'   = [loadOutcome   EXCEPT ![k] = "None"]
          /\ preempters'    = [preempters    EXCEPT ![k] = 0]
          /\ heldTaken'     = [heldTaken     EXCEPT ![k] = FALSE]
          /\ evicters'      = [evicters      EXCEPT ![k] = 0]
          /\ forfeited'     = [forfeited     EXCEPT ![k] = FALSE]
          /\ loadWorkerPc'  = [loadWorkerPc  EXCEPT ![k] = "Running"]
          /\ loadWorkerGen' = [loadWorkerGen EXCEPT ![k] = nextGen]
          /\ loadWorkerVal' = [loadWorkerVal EXCEPT ![k] = nextVal]
          /\ nextVal'       = nextVal + 1
          /\ valState'      = [valState      EXCEPT ![nextVal] = "InLoad"]
          /\ acqGen'        = [acqGen        EXCEPT ![a] = nextGen]
          /\ acqPc'         = [acqPc         EXCEPT ![a] = "WaitLoad"]
          /\ UNCHANGED <<cacheClosed, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
       [] slotState[k] = "Loading" ->
          \* Join in-flight load
          /\ loadWaiters' = [loadWaiters EXCEPT ![k] = @ + 1]
          /\ acqGen'      = [acqGen      EXCEPT ![a] = slotGen[k]]
          /\ acqPc'       = [acqPc       EXCEPT ![a] = "WaitLoad"]
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>
       [] OTHER ->
          \* Draining, TryingClose, Closing, Held: park on phaseDone
          /\ acqGen' = [acqGen EXCEPT ![a] = slotGen[k]]
          /\ acqPc'  = [acqPc  EXCEPT ![a] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>

\* Acquirer wakes after the load it waited on finishes (slot left "Loading" or gen changed)
AcqWakeLoad(a) ==
    LET k == acqKey[a] IN
    /\ acqPc[a] = "WaitLoad"
    /\ (slotGen[k] # acqGen[a] \/ slotState[k] # "Loading")
    /\ IF slotGen[k] = acqGen[a] /\ slotState[k] = "Active" /\ ~cacheClosed THEN
          \* Load succeeded and slot is still Active: atomically pin it
          /\ pins'        = [pins        EXCEPT ![k] = @ + 1]
          /\ acqLeaseVal' = [acqLeaseVal EXCEPT ![a] = slotVal[k]]
          /\ acqPc'       = [acqPc       EXCEPT ![a] = "Holding"]
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqKey, acqGen, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>
       ELSE IF cacheClosed THEN
          /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = acqGen[a] /\ slotState[k] \in {"Held", "Draining", "TryingClose", "Closing"} THEN
          \* Load was preempted into Held (or value immediately moved to Draining/Closing):
          \* retry from Start after current phase finishes (wait on phaseDone)
          /\ acqPc' = [acqPc EXCEPT ![a] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>
       ELSE IF a \in ArgAcquirers /\ ~acqRetriedArg[a] /\ loadOutcome[k] = "Err" THEN
          \* Arg caller joined a foreign load that failed -> retry once with own arg
          /\ acqRetriedArg' = [acqRetriedArg EXCEPT ![a] = TRUE]
          /\ acqPc'         = [acqPc         EXCEPT ![a] = "Start"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqLeaseVal, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>
       ELSE
          \* Normal load error verdict -> Done
          /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>

\* Acquirer cancels its caller ctx while waiting on Loading (if last waiter, cancels load!)
AcqCancelWaitLoad(a) ==
    LET k == acqKey[a] IN
    /\ acqPc[a] = "WaitLoad"
    /\ slotGen[k] = acqGen[a]
    /\ slotState[k] = "Loading"
    /\ loadWaiters' = [loadWaiters EXCEPT ![k] = @ - 1]
    /\ loadCancelled' = [loadCancelled EXCEPT ![k] = IF loadWaiters[k] = 1 THEN TRUE ELSE @]
    /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
    /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadHasArg, loadOutcome,
                   preempters, heldTaken, evicters, forfeited,
                   loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                   evVars, secVars, gcVars, closeVars, ghostVars>>

\* Acquirer wakes from WaitPhase once the observed phase ended (NEVER early on cacheClosed while still busy!)
AcqWakePhase(a) ==
    LET k == acqKey[a] IN
    /\ acqPc[a] = "WaitPhase"
    /\ (slotGen[k] # acqGen[a] \/ slotState[k] \in {"Absent", "Active", "Loading"})
    /\ acqPc' = [acqPc EXCEPT ![a] = IF cacheClosed THEN "Done" ELSE "Start"]
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                   evVars, secVars, gcVars, closeVars, ghostVars>>

\* Acquirer cancels caller ctx while parked in WaitPhase
AcqCancelWaitPhase(a) ==
    /\ acqPc[a] = "WaitPhase"
    /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg, acqCloseVal,
                   evVars, secVars, gcVars, closeVars, ghostVars>>

\* Acquirer releases its Lease under c.mu; if Cache.Close forfeited this draining slot and pins hits 0,
\* this releasing caller takes ownership of closing the value so it never leaks.
AcqRelease(a) ==
    LET k == acqKey[a]
        v == acqLeaseVal[a]
    IN
    /\ acqPc[a] = "Holding"
    /\ acqLeaseVal' = [acqLeaseVal EXCEPT ![a] = 0]
    /\ IF slotGen[k] = acqGen[a] /\ pins[k] > 0 THEN
          IF slotState[k] = "Draining" /\ forfeited[k] /\ pins[k] = 1 THEN
             /\ pins'        = [pins        EXCEPT ![k] = 0]
             /\ slotState'   = [slotState   EXCEPT ![k] = "Closing"]
             /\ valState'    = [valState    EXCEPT ![v] = "Closing"]
             /\ acqCloseVal' = [acqCloseVal EXCEPT ![a] = v]
             /\ acqPc'       = [acqPc       EXCEPT ![a] = "ClosingForfeited"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                            loadVars, acqKey, acqGen, acqRetriedArg, evVars, secVars, gcVars, closeVars,
                            closeCount, fnEnteredAfterClose>>
          ELSE
             /\ pins'  = [pins  EXCEPT ![k] = @ - 1]
             /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
             /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                            loadVars, acqKey, acqGen, acqRetriedArg, acqCloseVal,
                            evVars, secVars, gcVars, closeVars, ghostVars>>
       ELSE
          /\ acqPc' = [acqPc EXCEPT ![a] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqKey, acqGen, acqRetriedArg, acqCloseVal,
                         evVars, secVars, gcVars, closeVars, ghostVars>>

AcqFinishForfeitedClose(a) ==
    LET k == acqKey[a]
        v == acqCloseVal[a]
    IN
    /\ acqPc[a] = "ClosingForfeited"
    /\ FinishCloseSlot(k, v)
    /\ acqCloseVal' = [acqCloseVal EXCEPT ![a] = 0]
    /\ acqPc'       = [acqPc       EXCEPT ![a] = "Done"]
    /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqKey, acqGen, acqLeaseVal, acqRetriedArg,
                   evVars, secVars, gcVars, closeVars, fnEnteredAfterClose>>

\* ============================================================================
\* 2. CACHE-OWNED LOADER WORKER (runs LoadFunc outside c.mu)
\* ============================================================================

\* Loader finishes with value v (can happen even if loadCancelled or cacheClosed — ignoring cancel!)
LoadFinishOk(k) ==
    LET v == loadWorkerVal[k] IN
    /\ loadWorkerPc[k] = "Running"
    /\ slotGen[k] = loadWorkerGen[k]
    /\ slotState[k] = "Loading"
    /\ IF cacheClosed THEN
          \* Never publish into a closed cache: close v immediately without publishing
          /\ slotState'     = [slotState     EXCEPT ![k] = "Closing"]
          /\ slotVal'       = [slotVal       EXCEPT ![k] = v]
          /\ loadOutcome'   = [loadOutcome   EXCEPT ![k] = "Closed"]
          /\ valState'      = [valState      EXCEPT ![v] = "Closing"]
          /\ loadWorkerPc'  = [loadWorkerPc  EXCEPT ![k] = "ClosingLate"]
          /\ UNCHANGED <<cacheVars, slotGen, pins, loadWaiters, loadCancelled, loadHasArg,
                         preempters, heldTaken, evicters, forfeited, loadWorkerGen, loadWorkerVal,
                         acqVars, evVars, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
       ELSE
          \* Open cache: publish v to Active (even if preempters > 0, matching TestExclusive_LoadingIgnoresCancel:
          \* ModeIfAbsent sees Active -> ErrExists; ModeExclusive sees Active -> drains/closes v)
          /\ slotState'     = [slotState     EXCEPT ![k] = "Active"]
          /\ slotVal'       = [slotVal       EXCEPT ![k] = v]
          /\ loadOutcome'   = [loadOutcome   EXCEPT ![k] = "Ok"]
          /\ valState'      = [valState      EXCEPT ![v] = "Published"]
          /\ loadWorkerPc'  = [loadWorkerPc  EXCEPT ![k] = "Idle"]
          /\ loadWorkerVal' = [loadWorkerVal EXCEPT ![k] = 0]
          /\ UNCHANGED <<cacheVars, slotGen, pins, loadWaiters, loadCancelled, loadHasArg,
                         preempters, heldTaken, evicters, forfeited, loadWorkerGen,
                         acqVars, evVars, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>

\* Loader finishes closing a late value produced after cacheClosed
LoadFinishLateClose(k) ==
    LET v == loadWorkerVal[k] IN
    /\ loadWorkerPc[k] = "ClosingLate"
    /\ ClearSlot(k)
    /\ valState'      = [valState      EXCEPT ![v] = "Closed"]
    /\ closeCount'    = [closeCount    EXCEPT ![v] = @ + 1]
    /\ loadWorkerPc'  = [loadWorkerPc  EXCEPT ![k] = "Idle"]
    /\ loadWorkerVal' = [loadWorkerVal EXCEPT ![k] = 0]
    /\ UNCHANGED <<cacheVars, loadOutcome, loadWorkerGen,
                   acqVars, evVars, secVars, gcVars, closeVars, fnEnteredAfterClose>>

\* Loader returns an error or panics (v was never produced -> mark Unalloc/unused with closeCount 0)
LoadFinishErr(k) ==
    LET v == loadWorkerVal[k] IN
    /\ loadWorkerPc[k] = "Running"
    /\ slotGen[k] = loadWorkerGen[k]
    /\ slotState[k] = "Loading"
    /\ valState'      = [valState      EXCEPT ![v] = "Unalloc"]
    /\ loadOutcome'   = [loadOutcome   EXCEPT ![k] = IF cacheClosed THEN "Closed" ELSE "Err"]
    /\ loadWorkerPc'  = [loadWorkerPc  EXCEPT ![k] = "Idle"]
    /\ loadWorkerVal' = [loadWorkerVal EXCEPT ![k] = 0]
    /\ IF ~cacheClosed /\ preempters[k] > 0
       THEN HandOffToHeld(k)
       ELSE ClearSlot(k)
    /\ UNCHANGED <<cacheVars, loadWorkerGen,
                   acqVars, evVars, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>

\* ============================================================================
\* 3. EVICTER ACTIONS (Evict)
\* ============================================================================

EvictEnter(e, k) ==
    /\ evPc[e] = "Start"
    /\ evKey' = [evKey EXCEPT ![e] = k]
    /\ IF cacheClosed \/ slotState[k] = "Absent" THEN
          /\ evPc' = [evPc EXCEPT ![e] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evGen, evCloseVal,
                         secVars, gcVars, closeVars, ghostVars>>
       ELSE CASE slotState[k] = "Active" /\ (pins[k] = 0 \/ BugIgnorePinsOnEvict) ->
          /\ slotState'  = [slotState  EXCEPT ![k] = "Closing"]
          /\ valState'   = [valState   EXCEPT ![slotVal[k]] = "Closing"]
          /\ evGen'      = [evGen      EXCEPT ![e] = slotGen[k]]
          /\ evCloseVal' = [evCloseVal EXCEPT ![e] = slotVal[k]]
          /\ evPc'       = [evPc       EXCEPT ![e] = "ClosingVal"]
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
       [] slotState[k] = "Active" /\ pins[k] > 0 /\ ~BugIgnorePinsOnEvict ->
          /\ slotState' = [slotState EXCEPT ![k] = "Draining"]
          /\ evicters'  = [evicters  EXCEPT ![k] = @ + 1]
          /\ evGen'     = [evGen     EXCEPT ![e] = slotGen[k]]
          /\ evPc'      = [evPc      EXCEPT ![e] = "WaitDrain"]
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, forfeited,
                         loadVars, acqVars, evCloseVal, secVars, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Draining" ->
          /\ evicters' = [evicters EXCEPT ![k] = @ + 1]
          /\ evGen'    = [evGen    EXCEPT ![e] = slotGen[k]]
          /\ evPc'     = [evPc     EXCEPT ![e] = "WaitDrain"]
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, forfeited,
                         loadVars, acqVars, evCloseVal, secVars, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Loading" ->
          /\ evGen' = [evGen EXCEPT ![e] = slotGen[k]]
          /\ evPc'  = [evPc  EXCEPT ![e] = "WaitLoad"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evCloseVal,
                         secVars, gcVars, closeVars, ghostVars>>
       [] OTHER ->
          \* TryingClose, Closing, Held: wait out phase and return (false, nil)
          /\ evGen' = [evGen EXCEPT ![e] = slotGen[k]]
          /\ evPc'  = [evPc  EXCEPT ![e] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evCloseVal,
                         secVars, gcVars, closeVars, ghostVars>>

EvictWakeLoad(e) ==
    LET k == evKey[e] IN
    /\ evPc[e] = "WaitLoad"
    /\ (slotGen[k] # evGen[e] \/ slotState[k] # "Loading")
    /\ IF slotGen[k] = evGen[e] /\ slotState[k] = "Active" /\ ~cacheClosed THEN
          IF pins[k] = 0 \/ BugIgnorePinsOnEvict THEN
             /\ slotState'  = [slotState  EXCEPT ![k] = "Closing"]
             /\ valState'   = [valState   EXCEPT ![slotVal[k]] = "Closing"]
             /\ evCloseVal' = [evCloseVal EXCEPT ![e] = slotVal[k]]
             /\ evPc'       = [evPc       EXCEPT ![e] = "ClosingVal"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evKey, evGen, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
          ELSE
             /\ slotState' = [slotState EXCEPT ![k] = "Draining"]
             /\ evicters'  = [evicters  EXCEPT ![k] = @ + 1]
             /\ evPc'      = [evPc      EXCEPT ![e] = "WaitDrain"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, forfeited,
                            loadVars, acqVars, evKey, evGen, evCloseVal, secVars, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = evGen[e] /\ slotState[k] \in {"Held", "Draining", "TryingClose", "Closing"} THEN
          /\ evPc' = [evPc EXCEPT ![e] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evKey, evGen, evCloseVal,
                         secVars, gcVars, closeVars, ghostVars>>
       ELSE
          /\ evPc' = [evPc EXCEPT ![e] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evKey, evGen, evCloseVal,
                         secVars, gcVars, closeVars, ghostVars>>

EvictWakeDrain(e) ==
    LET k == evKey[e] IN
    /\ evPc[e] = "WaitDrain"
    /\ (slotGen[k] # evGen[e] \/ slotState[k] # "Draining" \/ pins[k] = 0)
    /\ IF slotGen[k] = evGen[e] /\ slotState[k] = "Draining" /\ pins[k] = 0 THEN
          /\ evicters'   = [evicters   EXCEPT ![k] = @ - 1]
          /\ slotState'  = [slotState  EXCEPT ![k] = "Closing"]
          /\ valState'   = [valState   EXCEPT ![slotVal[k]] = "Closing"]
          /\ evCloseVal' = [evCloseVal EXCEPT ![e] = slotVal[k]]
          /\ evPc'       = [evPc       EXCEPT ![e] = "ClosingVal"]
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, forfeited,
                         loadVars, acqVars, evKey, evGen, secVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
       ELSE
          /\ IF slotGen[k] = evGen[e] /\ evicters[k] > 0
             THEN evicters' = [evicters EXCEPT ![k] = @ - 1]
             ELSE UNCHANGED evicters
          /\ evPc' = [evPc EXCEPT ![e] = IF slotGen[k] = evGen[e] /\ slotState[k] \in {"Closing", "Held"}
                                         THEN "WaitPhase" ELSE "Done"]
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, forfeited,
                         loadVars, acqVars, evKey, evGen, evCloseVal, secVars, gcVars, closeVars, ghostVars>>

EvictCancelWaitDrain(e) ==
    LET k == evKey[e] IN
    /\ evPc[e] = "WaitDrain"
    /\ slotGen[k] = evGen[e]
    /\ slotState[k] = "Draining"
    /\ evicters' = [evicters EXCEPT ![k] = @ - 1]
    /\ IF ~BugRevertDrainIgnored /\ evicters[k] = 1 /\ preempters[k] = 0 /\ ~cacheClosed
       THEN slotState' = [slotState EXCEPT ![k] = "Active"]
       ELSE UNCHANGED slotState
    /\ evPc' = [evPc EXCEPT ![e] = "Done"]
    /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                   loadHasArg, loadOutcome, preempters, heldTaken, forfeited,
                   loadVars, acqVars, evKey, evGen, evCloseVal, secVars, gcVars, closeVars, ghostVars>>

EvictWakePhase(e) ==
    LET k == evKey[e] IN
    /\ evPc[e] = "WaitPhase"
    /\ (slotGen[k] # evGen[e] \/ slotState[k] \in {"Absent", "Active", "Loading"})
    /\ evPc' = [evPc EXCEPT ![e] = "Done"]
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evKey, evGen, evCloseVal,
                   secVars, gcVars, closeVars, ghostVars>>

EvictCancelWait(e) ==
    /\ evPc[e] \in {"WaitLoad", "WaitPhase"}
    /\ evPc' = [evPc EXCEPT ![e] = "Done"]
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evKey, evGen, evCloseVal,
                   secVars, gcVars, closeVars, ghostVars>>

EvictFinishClose(e) ==
    LET k == evKey[e]
        v == evCloseVal[e]
    IN
    /\ evPc[e] = "ClosingVal"
    /\ FinishCloseSlot(k, v)
    /\ evCloseVal' = [evCloseVal EXCEPT ![e] = 0]
    /\ evPc'       = [evPc       EXCEPT ![e] = "Done"]
    /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evKey, evGen,
                   secVars, gcVars, closeVars, fnEnteredAfterClose>>

\* ============================================================================
\* 4. SECTION ACTIONS (ModeExclusive / ModeIfAbsent / ModeIfIdle / ModeTryIfIdle)
\* ============================================================================

SecEnter(s, k) ==
    LET m == SecModeOf(s) IN
    /\ secPc[s] = "Start"
    /\ secKey' = [secKey EXCEPT ![s] = k]
    /\ IF cacheClosed THEN
          /\ secPc' = [secPc EXCEPT ![s] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE CASE slotState[k] = "Absent" ->
          \* Claim Absent slot immediately into Held(heldTaken=TRUE)
          /\ slotState'     = [slotState     EXCEPT ![k] = "Held"]
          /\ slotGen'       = [slotGen       EXCEPT ![k] = nextGen]
          /\ nextGen'       = nextGen + 1
          /\ slotVal'       = [slotVal       EXCEPT ![k] = 0]
          /\ pins'          = [pins          EXCEPT ![k] = 0]
          /\ loadWaiters'   = [loadWaiters   EXCEPT ![k] = 0]
          /\ loadCancelled' = [loadCancelled EXCEPT ![k] = FALSE]
          /\ loadHasArg'    = [loadHasArg    EXCEPT ![k] = FALSE]
          /\ preempters'    = [preempters    EXCEPT ![k] = 1]
          /\ heldTaken'     = [heldTaken     EXCEPT ![k] = TRUE]
          /\ evicters'      = [evicters      EXCEPT ![k] = 0]
          /\ forfeited'     = [forfeited     EXCEPT ![k] = FALSE]
          /\ secGen'        = [secGen        EXCEPT ![s] = nextGen]
          /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
          /\ secPc'         = [secPc         EXCEPT ![s] = "InFn"]
          /\ fnEnteredAfterClose' = (fnEnteredAfterClose \/ cacheClosed)
          /\ UNCHANGED <<cacheClosed, nextVal, loadOutcome, loadVars, acqVars, evVars,
                         secCloseVal, gcVars, closeVars, valState, closeCount>>
       [] m = "TryIfIdle" ->
          \* Non-waiting: any non-Absent state fails immediately with ErrExists
          /\ secPc' = [secPc EXCEPT ![s] = "Done"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Loading" ->
          IF m = "IfIdle" THEN
             \* IfIdle refuses Loading with ErrExists and cancels nothing
             /\ secPc' = [secPc EXCEPT ![s] = "Done"]
             /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                            secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
          ELSE
             \* Exclusive or IfAbsent: cancel load and register preempter claim
             /\ loadCancelled' = [loadCancelled EXCEPT ![k] = TRUE]
             /\ preempters'    = [preempters    EXCEPT ![k] = @ + 1]
             /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
             /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
             /\ secPc'         = [secPc         EXCEPT ![s] = "WaitLoad"]
             /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters,
                            loadHasArg, loadOutcome, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evVars, secCloseVal, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Active" ->
          IF m # "Exclusive" THEN
             /\ secPc' = [secPc EXCEPT ![s] = "Done"]
             /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                            secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
          ELSE IF pins[k] = 0 \/ BugIgnorePinsOnEvict THEN
             /\ slotState'     = [slotState     EXCEPT ![k] = "Closing"]
             /\ preempters'    = [preempters    EXCEPT ![k] = @ + 1]
             /\ valState'      = [valState      EXCEPT ![slotVal[k]] = "Closing"]
             /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
             /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
             /\ secCloseVal'   = [secCloseVal   EXCEPT ![s] = slotVal[k]]
             /\ secPc'         = [secPc         EXCEPT ![s] = "ClosingVal"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evVars, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
          ELSE
             /\ slotState'     = [slotState     EXCEPT ![k] = "Draining"]
             /\ preempters'    = [preempters    EXCEPT ![k] = @ + 1]
             /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
             /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
             /\ secPc'         = [secPc         EXCEPT ![s] = "WaitDrain"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evVars, secCloseVal, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Draining" ->
          IF m = "Exclusive" THEN
             /\ preempters'    = [preempters    EXCEPT ![k] = @ + 1]
             /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
             /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
             /\ secPc'         = [secPc         EXCEPT ![s] = "WaitDrain"]
             /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evVars, secCloseVal, gcVars, closeVars, ghostVars>>
          ELSE
             /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
             /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
             /\ secPc'         = [secPc         EXCEPT ![s] = "WaitPhase"]
             /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                            secCloseVal, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "TryingClose" ->
          \* TryingClose is reversible: wait without incrementing preempters
          /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
          /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
          /\ secPc'         = [secPc         EXCEPT ![s] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secCloseVal, gcVars, closeVars, ghostVars>>
       [] slotState[k] = "Held" /\ ~heldTaken[k] ->
          \* Claim unclaimed Held slot immediately
          /\ preempters'    = [preempters    EXCEPT ![k] = @ + 1]
          /\ heldTaken'     = [heldTaken     EXCEPT ![k] = TRUE]
          /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
          /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
          /\ secPc'         = [secPc         EXCEPT ![s] = "InFn"]
          /\ fnEnteredAfterClose' = (fnEnteredAfterClose \/ cacheClosed)
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, evicters, forfeited,
                         loadVars, acqVars, evVars, secCloseVal, gcVars, closeVars, valState, closeCount>>
       [] OTHER ->
          \* Closing or Held(heldTaken=TRUE): wait passively on phaseDone (no head-of-line hold!)
          /\ secGen'        = [secGen        EXCEPT ![s] = slotGen[k]]
          /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
          /\ secPc'         = [secPc         EXCEPT ![s] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secCloseVal, gcVars, closeVars, ghostVars>>

\* Release a section's preempter claim on slot k (if still matching slotGen[k])
SecReleasePreempt(s, k) ==
    IF secHasPreempt[s] /\ slotGen[k] = secGen[s] THEN
       LET newP == IF BugBoolPreempted THEN 0 ELSE IF preempters[k] > 0 THEN preempters[k] - 1 ELSE 0 IN
       /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
       /\ IF slotState[k] = "Held" /\ ~heldTaken[k] /\ newP = 0 THEN
             ClearSlot(k)
          ELSE IF slotState[k] = "Draining" /\ ~BugRevertDrainIgnored /\ newP = 0 /\ evicters[k] = 0 /\ ~cacheClosed THEN
             /\ preempters' = [preempters EXCEPT ![k] = 0]
             /\ slotState'  = [slotState  EXCEPT ![k] = "Active"]
             /\ UNCHANGED <<slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, heldTaken, evicters, forfeited>>
          ELSE
             /\ preempters' = [preempters EXCEPT ![k] = newP]
             /\ UNCHANGED <<slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, heldTaken, evicters, forfeited>>
    ELSE
       /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
       /\ UNCHANGED <<slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                      loadHasArg, preempters, heldTaken, evicters, forfeited>>

\* Section wakes after preempted Load ends
SecWakeLoad(s) ==
    LET k == secKey[s]
        m == SecModeOf(s)
    IN
    /\ secPc[s] = "WaitLoad"
    /\ (slotGen[k] # secGen[s] \/ slotState[k] # "Loading")
    /\ IF cacheClosed THEN
          /\ SecReleasePreempt(s, k)
          /\ secPc' = [secPc EXCEPT ![s] = "Done"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Held" /\ ~heldTaken[k] THEN
          \* Load failed and handed off to Held: claim it!
          /\ heldTaken' = [heldTaken EXCEPT ![k] = TRUE]
          /\ secPc'     = [secPc     EXCEPT ![s] = "InFn"]
          /\ fnEnteredAfterClose' = (fnEnteredAfterClose \/ cacheClosed)
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, evicters, forfeited,
                         loadVars, acqVars, evVars, secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, valState, closeCount>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Held" /\ heldTaken[k] THEN
          \* Another preempter took Held first; wait for baton pass
          /\ secPc' = [secPc EXCEPT ![s] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Active" THEN
          \* Load ignored cancel and published Active!
          IF m # "Exclusive" THEN
             /\ SecReleasePreempt(s, k)
             /\ secPc' = [secPc EXCEPT ![s] = "Done"]
             /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>
          ELSE IF pins[k] = 0 \/ BugIgnorePinsOnEvict THEN
             /\ slotState'   = [slotState   EXCEPT ![k] = "Closing"]
             /\ valState'    = [valState    EXCEPT ![slotVal[k]] = "Closing"]
             /\ secCloseVal' = [secCloseVal EXCEPT ![s] = slotVal[k]]
             /\ secPc'       = [secPc       EXCEPT ![s] = "ClosingVal"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evVars, secKey, secGen, secHasPreempt, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
          ELSE
             /\ slotState' = [slotState EXCEPT ![k] = "Draining"]
             /\ secPc'     = [secPc     EXCEPT ![s] = "WaitDrain"]
             /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                            loadVars, acqVars, evVars, secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Draining" /\ m = "Exclusive" THEN
          /\ secPc' = [secPc EXCEPT ![s] = "WaitDrain"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Closing" THEN
          /\ secPc' = [secPc EXCEPT ![s] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE
          \* Slot already moved on / gone -> re-enter from Start
          /\ SecReleasePreempt(s, k)
          /\ secPc' = [secPc EXCEPT ![s] = "Start"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>

\* Section wakes from WaitDrain
SecWakeDrain(s) ==
    LET k == secKey[s] IN
    /\ secPc[s] = "WaitDrain"
    /\ (slotGen[k] # secGen[s] \/ slotState[k] # "Draining" \/ pins[k] = 0)
    /\ IF cacheClosed THEN
          /\ SecReleasePreempt(s, k)
          /\ secPc' = [secPc EXCEPT ![s] = "Done"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Draining" /\ pins[k] = 0 THEN
          /\ slotState'   = [slotState   EXCEPT ![k] = "Closing"]
          /\ valState'    = [valState    EXCEPT ![slotVal[k]] = "Closing"]
          /\ secCloseVal' = [secCloseVal EXCEPT ![s] = slotVal[k]]
          /\ secPc'       = [secPc       EXCEPT ![s] = "ClosingVal"]
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, evVars, secKey, secGen, secHasPreempt, gcVars, closeVars, closeCount, fnEnteredAfterClose>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Held" /\ ~heldTaken[k] THEN
          /\ heldTaken' = [heldTaken EXCEPT ![k] = TRUE]
          /\ secPc'     = [secPc     EXCEPT ![s] = "InFn"]
          /\ fnEnteredAfterClose' = (fnEnteredAfterClose \/ cacheClosed)
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, evicters, forfeited,
                         loadVars, acqVars, evVars, secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, valState, closeCount>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] \in {"Closing", "Held"} THEN
          /\ secPc' = [secPc EXCEPT ![s] = "WaitPhase"]
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars,
                         secKey, secGen, secHasPreempt, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE
          /\ SecReleasePreempt(s, k)
          /\ secPc' = [secPc EXCEPT ![s] = "Start"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>

\* Section wakes from WaitPhase (either baton pass to unclaimed Held, or slot moved on)
SecWakePhase(s) ==
    LET k == secKey[s] IN
    /\ secPc[s] = "WaitPhase"
    /\ ( \/ slotGen[k] # secGen[s]
         \/ slotState[k] \in {"Absent", "Active", "Loading"}
         \/ (slotState[k] = "Held" /\ ~heldTaken[k]) )
    /\ IF cacheClosed THEN
          /\ SecReleasePreempt(s, k)
          /\ secPc' = [secPc EXCEPT ![s] = "Done"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE IF slotGen[k] = secGen[s] /\ slotState[k] = "Held" /\ ~heldTaken[k] THEN
          /\ IF secHasPreempt[s]
             THEN UNCHANGED <<preempters, secHasPreempt>>
             ELSE /\ preempters'    = [preempters    EXCEPT ![k] = @ + 1]
                  /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = TRUE]
          /\ heldTaken' = [heldTaken EXCEPT ![k] = TRUE]
          /\ secPc'     = [secPc     EXCEPT ![s] = "InFn"]
          /\ fnEnteredAfterClose' = (fnEnteredAfterClose \/ cacheClosed)
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, evicters, forfeited,
                         loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, valState, closeCount>>
       ELSE
          /\ SecReleasePreempt(s, k)
          /\ secPc' = [secPc EXCEPT ![s] = "Start"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>

\* Section caller cancels ctx while waiting
SecCancelWait(s) ==
    LET k == secKey[s] IN
    /\ secPc[s] \in {"WaitLoad", "WaitDrain", "WaitPhase"}
    /\ SecReleasePreempt(s, k)
    /\ secPc' = [secPc EXCEPT ![s] = "Done"]
    /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>

\* Section finishes closing the active value it took: enters InFn if cache still open, else releases & Done
SecFinishClose(s) ==
    LET k == secKey[s]
        v == secCloseVal[s]
    IN
    /\ secPc[s] = "ClosingVal"
    /\ valState'    = [valState   EXCEPT ![v] = "Closed"]
    /\ closeCount'  = [closeCount EXCEPT ![v] = @ + 1]
    /\ secCloseVal' = [secCloseVal EXCEPT ![s] = 0]
    /\ IF cacheClosed THEN
          /\ ClearSlot(k)
          /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
          /\ secPc'         = [secPc         EXCEPT ![s] = "Done"]
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, gcVars, closeVars, fnEnteredAfterClose>>
       ELSE
          \* Enter Held(heldTaken=TRUE) directly and run fn!
          /\ slotState'     = [slotState     EXCEPT ![k] = "Held"]
          /\ slotVal'       = [slotVal       EXCEPT ![k] = 0]
          /\ pins'          = [pins          EXCEPT ![k] = 0]
          /\ loadWaiters'   = [loadWaiters   EXCEPT ![k] = 0]
          /\ loadCancelled' = [loadCancelled EXCEPT ![k] = FALSE]
          /\ loadHasArg'    = [loadHasArg    EXCEPT ![k] = FALSE]
          /\ heldTaken'     = [heldTaken     EXCEPT ![k] = TRUE]
          /\ evicters'      = [evicters      EXCEPT ![k] = 0]
          /\ forfeited'     = [forfeited     EXCEPT ![k] = FALSE]
          /\ secPc'         = [secPc         EXCEPT ![s] = "InFn"]
          /\ fnEnteredAfterClose' = (fnEnteredAfterClose \/ cacheClosed)
          /\ UNCHANGED <<cacheVars, slotGen, loadOutcome, preempters, loadVars, acqVars, evVars,
                         secKey, secGen, secHasPreempt, gcVars, closeVars>>

\* Section finishes closing the active value it took, but caller ctx cancelled before entering fn
SecFinishCloseCancelled(s) ==
    LET k    == secKey[s]
        v    == secCloseVal[s]
        newP == IF preempters[k] > 0 THEN preempters[k] - 1 ELSE 0
    IN
    /\ secPc[s] = "ClosingVal"
    /\ ~cacheClosed
    /\ valState'      = [valState      EXCEPT ![v] = "Closed"]
    /\ closeCount'    = [closeCount    EXCEPT ![v] = @ + 1]
    /\ secCloseVal'   = [secCloseVal   EXCEPT ![s] = 0]
    /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
    /\ secPc'         = [secPc         EXCEPT ![s] = "Done"]
    /\ IF newP > 0 THEN
          /\ slotState'     = [slotState     EXCEPT ![k] = "Held"]
          /\ slotVal'       = [slotVal       EXCEPT ![k] = 0]
          /\ pins'          = [pins          EXCEPT ![k] = 0]
          /\ loadWaiters'   = [loadWaiters   EXCEPT ![k] = 0]
          /\ loadCancelled' = [loadCancelled EXCEPT ![k] = FALSE]
          /\ loadHasArg'    = [loadHasArg    EXCEPT ![k] = FALSE]
          /\ preempters'    = [preempters    EXCEPT ![k] = newP]
          /\ heldTaken'     = [heldTaken     EXCEPT ![k] = FALSE]
          /\ evicters'      = [evicters      EXCEPT ![k] = 0]
          /\ forfeited'     = [forfeited     EXCEPT ![k] = FALSE]
          /\ UNCHANGED <<cacheVars, slotGen, loadOutcome, loadVars, acqVars, evVars,
                         secKey, secGen, gcVars, closeVars, fnEnteredAfterClose>>
       ELSE
          /\ ClearSlot(k)
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars,
                         secKey, secGen, gcVars, closeVars, fnEnteredAfterClose>>

\* Section exits fn (normally or via panic): baton-pass to next preempter if open & preempters > 0, else Absent
SecExitFn(s) ==
    LET k    == secKey[s]
        newP == IF preempters[k] > 0 THEN preempters[k] - 1 ELSE 0
    IN
    /\ secPc[s] = "InFn"
    /\ secHasPreempt' = [secHasPreempt EXCEPT ![s] = FALSE]
    /\ secPc'         = [secPc         EXCEPT ![s] = "Done"]
    /\ IF ~cacheClosed /\ newP > 0 THEN
          /\ preempters' = [preempters EXCEPT ![k] = newP]
          /\ heldTaken'  = [heldTaken  EXCEPT ![k] = FALSE]
          /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, evicters, forfeited,
                         loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>
       ELSE
          /\ ClearSlot(k)
          /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secKey, secGen, secCloseVal, gcVars, closeVars, ghostVars>>

\* ============================================================================
\* 5. GC / TryEvict ACTIONS (non-blocking TryClose)
\* ============================================================================

GCStart(k) ==
    /\ gcPc = "Idle"
    /\ ~cacheClosed
    /\ slotState[k] = "Active"
    /\ pins[k] = 0
    /\ preempters[k] = 0
    /\ slotState' = [slotState EXCEPT ![k] = "TryingClose"]
    /\ gcKey'     = k
    /\ gcGen'     = slotGen[k]
    /\ gcVal'     = slotVal[k]
    /\ gcPc'      = "TryClosing"
    /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                   loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                   loadVars, acqVars, evVars, secVars, closeVars, ghostVars>>

GCTryCloseOk ==
    LET k == gcKey
        v == gcVal
    IN
    /\ gcPc = "TryClosing"
    /\ FinishCloseSlot(k, v)
    /\ gcVal' = 0
    /\ gcPc'  = "Done"
    /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secVars, gcKey, gcGen, closeVars, fnEnteredAfterClose>>

GCTryCloseDecline ==
    LET k == gcKey
        v == gcVal
    IN
    /\ gcPc = "TryClosing"
    /\ IF cacheClosed /\ ~BugDeclineResurrectsOnClosed THEN
          \* Escalate declined TryClose to mandatory Close() on a closed cache!
          /\ slotState' = [slotState EXCEPT ![k] = "Closing"]
          /\ valState'  = [valState  EXCEPT ![v] = "Closing"]
          /\ gcPc'      = "EscalatingClose"
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, evVars, secVars, gcKey, gcGen, gcVal, closeVars, closeCount, fnEnteredAfterClose>>
       ELSE
          \* Restore Active (buggy if cacheClosed /\ BugDeclineResurrectsOnClosed!)
          /\ slotState' = [slotState EXCEPT ![k] = "Active"]
          /\ gcVal'     = 0
          /\ gcPc'      = "Done"
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, evVars, secVars, gcKey, gcGen, closeVars, ghostVars>>

GCFinishEscalatedClose ==
    LET k == gcKey
        v == gcVal
    IN
    /\ gcPc = "EscalatingClose"
    /\ ClearSlot(k)
    /\ valState'   = [valState   EXCEPT ![v] = "Closed"]
    /\ closeCount' = [closeCount EXCEPT ![v] = @ + 1]
    /\ gcVal'      = 0
    /\ gcPc'       = "Done"
    /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secVars, gcKey, gcGen, closeVars, fnEnteredAfterClose>>

\* Allow GC to finish without firing (models no GC tick occurring)
GCSkip ==
    /\ gcPc = "Idle"
    /\ gcPc' = "Done"
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcKey, gcGen, gcVal, closeVars, ghostVars>>

\* ============================================================================
\* 6. Cache.Close(ctx) ACTIONS (bounded wait on busy slots; always closes healthy slots)
\* ============================================================================

CacheCloseBegin ==
    /\ closePc = "Idle"
    /\ cacheClosed'   = TRUE
    /\ loadCancelled' = [k \in Keys |-> IF slotState[k] = "Loading" THEN TRUE ELSE loadCancelled[k]]
    /\ slotState'     = [k \in Keys |->
                            IF slotState[k] = "Held" /\ ~heldTaken[k] THEN "Absent"
                            ELSE IF slotState[k] = "Active" /\ pins[k] > 0 THEN "Draining"
                            ELSE slotState[k]]
    /\ slotGen'       = [k \in Keys |-> IF slotState[k] = "Held" /\ ~heldTaken[k] THEN 0 ELSE slotGen[k]]
    /\ preempters'    = [k \in Keys |-> IF slotState[k] = "Held" /\ ~heldTaken[k] THEN 0 ELSE preempters[k]]
    /\ closePending'  = {k \in Keys : slotState[k] # "Absent" /\ ~(slotState[k] = "Held" /\ ~heldTaken[k])}
    /\ closePc'       = "Running"
    /\ UNCHANGED <<nextVal, nextGen, slotVal, pins, loadWaiters, loadHasArg,
                   loadOutcome, heldTaken, evicters, forfeited,
                   loadVars, acqVars, evVars, secVars, gcVars,
                   closeCurKey, closeCurGen, closeCurVal, closeTimedOut, ghostVars>>

\* Pick next key from closePending: healthy uncontested Active(pins=0) ALWAYS closes even if closeTimedOut!
CacheCloseStep(k) ==
    /\ closePc = "Running"
    /\ k \in closePending
    /\ closeCurKey' = k
    /\ closeCurGen' = slotGen[k]
    /\ IF slotState[k] = "Absent" THEN
          /\ closePending' = closePending \ {k}
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                         closePc, closeCurVal, closeTimedOut, ghostVars>>
       ELSE IF slotState[k] = "Active" /\ pins[k] = 0 THEN
          \* Healthy uncontested entry: always close it regardless of closeTimedOut!
          /\ slotState'    = [slotState EXCEPT ![k] = "Closing"]
          /\ valState'     = [valState  EXCEPT ![slotVal[k]] = "Closing"]
          /\ closeCurVal'  = slotVal[k]
          /\ closePending' = closePending \ {k}
          /\ closePc'      = "ClosingVal"
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, evVars, secVars, gcVars, closeTimedOut, closeCount, fnEnteredAfterClose>>
       ELSE IF slotState[k] = "Draining" /\ pins[k] = 0 THEN
          /\ slotState'    = [slotState EXCEPT ![k] = "Closing"]
          /\ valState'     = [valState  EXCEPT ![slotVal[k]] = "Closing"]
          /\ closeCurVal'  = slotVal[k]
          /\ closePending' = closePending \ {k}
          /\ closePc'      = "ClosingVal"
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, evVars, secVars, gcVars, closeTimedOut, closeCount, fnEnteredAfterClose>>
       ELSE IF slotState[k] = "Draining" /\ pins[k] > 0 THEN
          IF closeTimedOut THEN
             \* Deadline already spent: forfeit to last Lease.Release()
             /\ forfeited'    = [forfeited EXCEPT ![k] = TRUE]
             /\ closePending' = closePending \ {k}
             /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                            loadHasArg, loadOutcome, preempters, heldTaken, evicters,
                            loadVars, acqVars, evVars, secVars, gcVars, closePc, closeCurVal, closeTimedOut, ghostVars>>
          ELSE
             /\ closePc' = "WaitDrain"
             /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                            closePending, closeCurVal, closeTimedOut, ghostVars>>
       ELSE
          \* Loading, TryingClose, Closing, Held(heldTaken=TRUE)
          IF closeTimedOut THEN
             /\ closePending' = closePending \ {k}
             /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                            closePc, closeCurVal, closeTimedOut, ghostVars>>
          ELSE
             /\ closePc' = "WaitPhase"
             /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                            closePending, closeCurVal, closeTimedOut, ghostVars>>

CacheCloseWakeDrain ==
    LET k == closeCurKey IN
    /\ closePc = "WaitDrain"
    /\ (slotGen[k] # closeCurGen \/ slotState[k] # "Draining" \/ pins[k] = 0)
    /\ IF slotGen[k] = closeCurGen /\ slotState[k] = "Draining" /\ pins[k] = 0 THEN
          /\ slotState'    = [slotState EXCEPT ![k] = "Closing"]
          /\ valState'     = [valState  EXCEPT ![slotVal[k]] = "Closing"]
          /\ closeCurVal'  = slotVal[k]
          /\ closePending' = closePending \ {k}
          /\ closePc'      = "ClosingVal"
          /\ UNCHANGED <<cacheVars, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                         loadHasArg, loadOutcome, preempters, heldTaken, evicters, forfeited,
                         loadVars, acqVars, evVars, secVars, gcVars, closeCurKey, closeCurGen, closeTimedOut, closeCount, fnEnteredAfterClose>>
       ELSE
          /\ closePending' = closePending \ {k}
          /\ closePc'      = "Running"
          /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                         closeCurKey, closeCurGen, closeCurVal, closeTimedOut, ghostVars>>

CacheCloseTimeoutDrain ==
    LET k == closeCurKey IN
    /\ closePc = "WaitDrain"
    /\ slotGen[k] = closeCurGen
    /\ slotState[k] = "Draining"
    /\ pins[k] > 0
    /\ forfeited'     = [forfeited EXCEPT ![k] = TRUE]
    /\ closeTimedOut' = TRUE
    /\ closePending'  = closePending \ {k}
    /\ closePc'       = "Running"
    /\ UNCHANGED <<cacheVars, slotState, slotGen, slotVal, pins, loadWaiters, loadCancelled,
                   loadHasArg, loadOutcome, preempters, heldTaken, evicters,
                   loadVars, acqVars, evVars, secVars, gcVars, closeCurKey, closeCurGen, closeCurVal, ghostVars>>

CacheCloseWakePhase ==
    LET k == closeCurKey IN
    /\ closePc = "WaitPhase"
    /\ (slotGen[k] # closeCurGen \/ slotState[k] = "Absent")
    /\ closePending' = closePending \ {k}
    /\ closePc'      = "Running"
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                   closeCurKey, closeCurGen, closeCurVal, closeTimedOut, ghostVars>>

CacheCloseTimeoutPhase ==
    LET k == closeCurKey IN
    /\ closePc = "WaitPhase"
    /\ closeTimedOut' = TRUE
    /\ closePending'  = closePending \ {k}
    /\ closePc'       = "Running"
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                   closeCurKey, closeCurGen, closeCurVal, ghostVars>>

CacheCloseFinishVal ==
    LET k == closeCurKey
        v == closeCurVal
    IN
    /\ closePc = "ClosingVal"
    /\ ClearSlot(k)
    /\ valState'    = [valState   EXCEPT ![v] = "Closed"]
    /\ closeCount'  = [closeCount EXCEPT ![v] = @ + 1]
    /\ closeCurVal' = 0
    /\ closePc'     = "Running"
    /\ UNCHANGED <<cacheVars, loadOutcome, loadVars, acqVars, evVars, secVars, gcVars,
                   closePending, closeCurKey, closeCurGen, closeTimedOut, fnEnteredAfterClose>>

CacheCloseFinish ==
    /\ closePc = "Running"
    /\ closePending = {}
    /\ closePc' = "Done"
    /\ UNCHANGED <<cacheVars, slotVars, loadVars, acqVars, evVars, secVars, gcVars,
                   closePending, closeCurKey, closeCurGen, closeCurVal, closeTimedOut, ghostVars>>

\* ============================================================================
\* NEXT-STATE RELATION
\* ============================================================================

AllSettled ==
    /\ \A a \in Acquirers : acqPc[a] = "Done"
    /\ \A e \in Evicters  : evPc[e]  = "Done"
    /\ \A s \in Sections  : secPc[s] = "Done"
    /\ \A k \in Keys      : loadWorkerPc[k] = "Idle"
    /\ gcPc = "Done"
    /\ closePc = "Done"

Terminated == AllSettled /\ UNCHANGED vars

Next ==
    \/ Terminated
    \/ \E a \in Acquirers, k \in Keys : AcqEnter(a, k)
    \/ \E a \in Acquirers : AcqWakeLoad(a)
    \/ \E a \in Acquirers : AcqCancelWaitLoad(a)
    \/ \E a \in Acquirers : AcqWakePhase(a)
    \/ \E a \in Acquirers : AcqCancelWaitPhase(a)
    \/ \E a \in Acquirers : AcqRelease(a)
    \/ \E a \in Acquirers : AcqFinishForfeitedClose(a)
    \/ \E k \in Keys : LoadFinishOk(k)
    \/ \E k \in Keys : LoadFinishLateClose(k)
    \/ \E k \in Keys : LoadFinishErr(k)
    \/ \E e \in Evicters, k \in Keys : EvictEnter(e, k)
    \/ \E e \in Evicters : EvictWakeLoad(e)
    \/ \E e \in Evicters : EvictWakeDrain(e)
    \/ \E e \in Evicters : EvictCancelWaitDrain(e)
    \/ \E e \in Evicters : EvictWakePhase(e)
    \/ \E e \in Evicters : EvictCancelWait(e)
    \/ \E e \in Evicters : EvictFinishClose(e)
    \/ \E s \in Sections, k \in Keys : SecEnter(s, k)
    \/ \E s \in Sections : SecWakeLoad(s)
    \/ \E s \in Sections : SecWakeDrain(s)
    \/ \E s \in Sections : SecWakePhase(s)
    \/ \E s \in Sections : SecCancelWait(s)
    \/ \E s \in Sections : SecFinishClose(s)
    \/ \E s \in Sections : SecFinishCloseCancelled(s)
    \/ \E s \in Sections : SecExitFn(s)
    \/ \E k \in Keys : GCStart(k)
    \/ GCTryCloseOk
    \/ GCTryCloseDecline
    \/ GCFinishEscalatedClose
    \/ GCSkip
    \/ CacheCloseBegin
    \/ \E k \in Keys : CacheCloseStep(k)
    \/ CacheCloseWakeDrain
    \/ CacheCloseTimeoutDrain
    \/ CacheCloseWakePhase
    \/ CacheCloseTimeoutPhase
    \/ CacheCloseFinishVal
    \/ CacheCloseFinish

\* Weak fairness on completion / wakeup steps (every started I/O or actor step eventually progresses)
Fairness ==
    /\ \A a \in Acquirers :
          /\ WF_vars(\E k \in Keys : AcqEnter(a, k))
          /\ WF_vars(AcqWakeLoad(a))
          /\ WF_vars(AcqWakePhase(a))
          /\ WF_vars(AcqRelease(a))
          /\ WF_vars(AcqFinishForfeitedClose(a))
    /\ \A k \in Keys :
          /\ WF_vars(LoadFinishOk(k) \/ LoadFinishErr(k))
          /\ WF_vars(LoadFinishLateClose(k))
    /\ \A e \in Evicters :
          /\ WF_vars(\E k \in Keys : EvictEnter(e, k))
          /\ WF_vars(EvictWakeLoad(e))
          /\ WF_vars(EvictWakeDrain(e))
          /\ WF_vars(EvictWakePhase(e))
          /\ WF_vars(EvictFinishClose(e))
    /\ \A s \in Sections :
          /\ WF_vars(\E k \in Keys : SecEnter(s, k))
          /\ WF_vars(SecWakeLoad(s))
          /\ WF_vars(SecWakeDrain(s))
          /\ WF_vars(SecWakePhase(s))
          /\ WF_vars(SecFinishClose(s))
          /\ WF_vars(SecExitFn(s))
    /\ WF_vars(GCTryCloseOk \/ GCTryCloseDecline)
    /\ WF_vars(GCFinishEscalatedClose)
    /\ WF_vars(GCSkip)
    /\ WF_vars(CacheCloseBegin)
    /\ \A k \in Keys : WF_vars(CacheCloseStep(k))
    /\ WF_vars(CacheCloseWakeDrain \/ CacheCloseTimeoutDrain)
    /\ WF_vars(CacheCloseWakePhase \/ CacheCloseTimeoutPhase)
    /\ WF_vars(CacheCloseFinishVal)
    /\ WF_vars(CacheCloseFinish)

Spec == Init /\ [][Next]_vars
LiveSpec == Spec /\ Fairness

\* ============================================================================
\* SAFETY INVARIANTS
\* ============================================================================

\* 1. At most one Published value per key, and never simultaneously with a Section inside fn
InvSingleLiveValue ==
    /\ \A k \in Keys :
          LET inFn == {s \in Sections : secPc[s] = "InFn" /\ secKey[s] = k} IN
          (Cardinality(inFn) > 0 => slotVal[k] = 0)
    /\ \A v \in 1..MaxVals :
          valState[v] = "Published" =>
              \E k \in Keys : slotVal[k] = v /\ slotState[k] \in {"Active", "Draining", "TryingClose"}

\* 2. A value held by any active Lease is NEVER Closing or Closed (closeCount == 0, valState == Published)
InvLeasePinSafety ==
    \A a \in Acquirers :
        acqLeaseVal[a] > 0 =>
            /\ valState[acqLeaseVal[a]] = "Published"
            /\ closeCount[acqLeaseVal[a]] = 0

\* 3. Exact pin reference count per key
InvPinCountExact ==
    \A k \in Keys :
        pins[k] = Cardinality({a \in Acquirers : acqPc[a] = "Holding" /\ acqKey[a] = k /\ acqGen[a] = slotGen[k]})

\* 4. Mutual exclusion of Sections inside fn per key, and zero pins while inside fn
InvSectionMutualExclusion ==
    \A k \in Keys :
        LET inFn == {s \in Sections : secPc[s] = "InFn" /\ secKey[s] = k} IN
        /\ Cardinality(inFn) <= 1
        /\ (Cardinality(inFn) = 1 => slotState[k] = "Held" /\ heldTaken[k] /\ pins[k] = 0)

\* 5. No Section ever enters fn after Cache.Close started
InvNoFnAfterCacheCloseStart ==
    ~fnEnteredAfterClose

\* 6. No double close ever, and once settled after Cache.Close every published/closing value was closed once & all slots Absent
InvNoDoubleCloseAndNoLeak ==
    /\ \A v \in 1..MaxVals : closeCount[v] <= 1
    /\ (cacheClosed /\ AllSettled) =>
          /\ \A k \in Keys : slotState[k] = "Absent"
          /\ \A v \in 1..MaxVals : valState[v] \in {"Unalloc", "Closed"}
          /\ \A v \in 1..MaxVals : (valState[v] = "Closed") => (closeCount[v] = 1)

\* 7. No wedged Held or Draining slot, and exact preempters accounting
InvNoWedgedSlot ==
    \A k \in Keys :
        /\ ~(slotState[k] = "Held" /\ ~heldTaken[k] /\ preempters[k] = 0)
        /\ ~(slotState[k] = "Draining" /\ evicters[k] = 0 /\ preempters[k] = 0 /\ ~cacheClosed)
        /\ preempters[k] = Cardinality({s \in Sections : secHasPreempt[s] /\ secKey[s] = k /\ secGen[s] = slotGen[k]})

\* 8. Healthy uncontested keys are ALWAYS closed by CacheCloseFinish (even if another key timed out!)
InvHealthyClosedAtCloseFinish ==
    (closePc = "Done") =>
        \A k \in Keys : ~(slotState[k] = "Active" /\ pins[k] = 0)

\* ============================================================================
\* LIVENESS PROPERTIES
\* ============================================================================

LiveAllTerminate == <>AllSettled

LiveAllValuesClosedAfterClose ==
    <>(cacheClosed /\ AllSettled /\ (\A k \in Keys : slotState[k] = "Absent"))

=============================================================================
