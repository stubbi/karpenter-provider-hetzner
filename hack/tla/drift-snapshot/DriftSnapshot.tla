---------------------------- MODULE DriftSnapshot ----------------------------
(***************************************************************************)
(* The shared server snapshot that serves drift checks (GetForDrift).      *)
(*                                                                         *)
(* Code: stubbi/karpenter-provider-hetzner main 6fed675, Karpenter core     *)
(* sigs.k8s.io/karpenter v1.15.3, hcloud-go v2.54.0.  "snap" is            *)
(* pkg/providers/instance/snapshot.go, "inst" pkg/providers/instance/      *)
(* instance.go, "cp" pkg/cloudprovider/cloudprovider.go.                   *)
(*                                                                         *)
(* Core runs IsDrifted for a NodeClaim on every event of a pod on its node *)
(* (core nodeclaim/disruption/controller.go:120, drift.go:111).  IsDrifted *)
(* (cp:469-485, under the 2 min read budget) asks GetForDrift (inst:483-  *)
(* 494) for the NodeClaim's server; nil means "no drift" (cp:483-485).     *)
(*                                                                         *)
(*   Start(c)        a drift check enters Get (snap:113) and ensureFresh   *)
(*                   (snap:194-216) under the lock: a snapshot younger     *)
(*                   than TTL is used (197-199); before retryAt a stale    *)
(*                   copy younger than MaxAge is used, otherwise the check *)
(*                   fails (201-205, staleErrLocked 233-241); else the     *)
(*                   caller starts the refresh or joins the one in flight  *)
(*                   (206-216) and waits (218-222).                        *)
(*   Cancel(c)       the caller's context ends while it waits (snap:220,   *)
(*                   141): an error for that caller only; the refresh or   *)
(*                   lookup it started runs on (WithoutCancel, 213, 156).  *)
(*   Recheck(c)      after the refresh it waited for: success uses the new *)
(*                   copy (223-225); a failure re-checks the old copy's    *)
(*                   age under the lock (226-228).                         *)
(*   Get(c)          snap:118-137 under the lock: a listed server is       *)
(*                   returned; otherwise the live lookup of that ID is     *)
(*                   reused if it finished in this generation, joined if   *)
(*                   in flight, refused while its failure backs off        *)
(*                   (126-129), or started (130, startLookupLocked 148-158)*)
(*                   and waited for (139-144).                             *)
(*   RefreshObserve  the list request (snap:246, inst:497-512) reaches     *)
(*                   hcloud; the label-selector list may show hcloud's     *)
(*                   state as of up to Lag earlier (assumption).           *)
(*   RefreshOk       snap:248-286: the copy is replaced, fetchedAt = now   *)
(*                   (264), backoff reset, generation bumped (273),        *)
(*                   finished lookups dropped (274-278), failure records   *)
(*                   of listed or long-idle IDs dropped (279-283); every   *)
(*                   waiter wakes (285-286).                               *)
(*   RefreshFail     snap:251-255: the list failed (API down, 429, 5xx, or *)
(*                   the RefreshTimeout of 244): backoff grows (290-296),  *)
(*                   the copy is kept; every waiter wakes.                 *)
(*   LookupObserve   the GET /servers/{id} (snap:163, inst:462-478)        *)
(*                   reaches hcloud; GET by ID is read-your-writes         *)
(*                   (assumption).                                         *)
(*   LookupOk/Fail   snap:165-188: a failure or an answer from an older    *)
(*                   generation leaves the map (169-173); a failure backs  *)
(*                   the ID off (174-183); waiters get the result (188).   *)
(*   Tick            time passes.  Local work between critical sections    *)
(*                   takes no time; requests and waits do.  A request in   *)
(*                   flight is answered or failed within RT ticks; while   *)
(*                   the API is healthy it is answered within RT.          *)
(*   Create/Delete   servers appear and disappear in hcloud.               *)
(*   Down/Up         the API fails every request (outage, rate limit).     *)
(*                                                                         *)
(* Time is scaled; the constants keep the code's order (see README).       *)
(* Ages are kept instead of timestamps and saturate, so the state space is *)
(* finite while time runs forever.                                         *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
  Callers,        \* concurrent drift checks (goroutines of core's controller)
  Servers,        \* server IDs that drift checks ask about
  Initial,        \* servers that exist at the start
  TTL,            \* DefaultSnapshotTTL (snap:22)
  RT,             \* refreshTimeout(TTL) = max(TTL, 30 s) (snap:299-304)
  MaxAge,         \* snapshotMaxAge (snap:27)
  BMin, BMax,     \* snapshotBackoffMin/Max (snap:31-32)
  FCap,           \* failures beyond FCap back off as FCap does (BMin*2^(FCap-1) >= BMax)
  Idle,           \* lookupFailureIdle (snap:39)
  Lag,            \* how far behind hcloud's state a list may be (assumption)
  MaxDowns,       \* number of API outages in a behaviour
  MaxCancels,     \* number of caller cancellations in a behaviour
  FreshBound,     \* claimed bound on the age of any answer
  HealthyBound,   \* claimed bound on the age of an answer when nothing failed
  LiveMode        \* liveness runs: track ansFresh, and a caller starts at most one
                  \* check per tick (no Zeno behaviours); FALSE keeps both constant

ASSUME
  /\ Initial \subseteq Servers
  /\ 0 < BMin /\ BMin < TTL /\ TTL <= RT /\ RT < BMax /\ BMax < MaxAge /\ MaxAge < Idle
  /\ FCap \in Nat \ {0}
  /\ Lag \in Nat /\ MaxDowns \in Nat /\ MaxCancels \in Nat /\ LiveMode \in BOOLEAN

Min(a, b) == IF a < b THEN a ELSE b

RECURSIVE Pow2(_)
Pow2(n) == IF n = 0 THEN 1 ELSE 2 * Pow2(n - 1)

\* backoffFor (snap:290-296)
Backoff(n) == Min(BMin * Pow2(n - 1), BMax)

ASSUME Backoff(FCap) = BMax

\* Ages saturate one above the largest value any property compares with.
AgeCap == FreshBound + 1

VARIABLES
  \* hcloud
  phase,      \* "none" (not created yet), "live", "gone"
  bornAge,    \* ticks since the server was created (saturates at Lag + 1)
  goneAge,    \* ticks since it was deleted (saturates at Lag + 1)
  apiUp, downs,
  \* serverSnapshot (snap:46-73)
  valid,      \* a list has succeeded once
  snap,       \* the IDs in servers
  fetchedAge, \* now - fetchedAt (saturates at MaxAge)
  failures,   \* consecutive failed refreshes (saturates at FCap)
  retryIn,    \* retryAt - now, 0 when not in the future
  inflight,   \* a refresh call exists
  rq,         \* the refresh request: "none", "sent", "seen" (reached hcloud)
  rqElapsed,  \* ticks since it was sent
  rqView,     \* what the list returned
  lk,         \* lookups[id]: "none", "flight", "done"
  lkCur,      \* the lookup started in the current generation (l.gen = s.gen)
  lkReq,      \* the GET of the lookup: "none", "sent", "seen"
  lkElapsed,  \* ticks since the GET was sent
  lkVal,      \* what the GET saw: "found" or "notfound"
  lfCount,    \* lookupFailures[id].count (0: no record; saturates at FCap)
  lfRetryIn,  \* lookupFailures[id].retryAt - now
  \* callers
  pc,         \* "idle", "waitR", "recheck", "get", "waitL"
  tgt,        \* the server the check asks about
  rres,       \* the result of the refresh the caller waited for: "ok", "err"
  cancels,
  \* ghosts
  viewAge,    \* how old hcloud's state in the snapshot is (since the list saw it)
  rqViewAge,  \* the same for the list in flight
  lkAge,      \* how old hcloud's state in the lookup's answer is
  anyFailure, \* some request has failed
  viol,       \* properties an answer broke
  ansFresh,   \* the caller's last answer was a server or "not found" within HealthyBound
  busy        \* the caller started a check in this tick (LiveMode only)

hcloud   == <<phase, bornAge, goneAge, apiUp, downs>>
snapVars == <<valid, snap, fetchedAge, failures, retryIn, inflight, rq, rqElapsed, rqView>>
lkVars   == <<lk, lkCur, lkReq, lkElapsed, lkVal, lfCount, lfRetryIn>>
callVars == <<pc, tgt, rres, cancels>>
ghosts   == <<viewAge, rqViewAge, lkAge, anyFailure, viol, ansFresh, busy>>
vars     == <<hcloud, snapVars, lkVars, callVars, ghosts>>

LagCap == Lag + 1

\* The target of an idle caller does not matter; it is kept at one value.
NoTgt == CHOOSE s \in Initial : TRUE

\* The server existed d ticks ago (d <= Lag).
ExistedAgo(s, d) ==
  /\ phase[s] /= "none"
  /\ bornAge[s] >= d
  /\ ~(phase[s] = "gone" /\ goneAge[s] >= d)

TypeOK ==
  /\ phase \in [Servers -> {"none", "live", "gone"}]
  /\ bornAge \in [Servers -> 0..LagCap] /\ goneAge \in [Servers -> 0..LagCap]
  /\ apiUp \in BOOLEAN /\ downs \in 0..MaxDowns
  /\ valid \in BOOLEAN /\ snap \subseteq Servers
  /\ fetchedAge \in 0..MaxAge /\ failures \in 0..FCap /\ retryIn \in 0..BMax
  /\ inflight \in BOOLEAN /\ rq \in {"none", "sent", "seen"} /\ rqElapsed \in 0..RT
  /\ rqView \subseteq Servers
  /\ lk \in [Servers -> {"none", "flight", "done"}] /\ lkCur \in [Servers -> BOOLEAN]
  /\ lkReq \in [Servers -> {"none", "sent", "seen"}] /\ lkElapsed \in [Servers -> 0..RT]
  /\ lkVal \in [Servers -> {"found", "notfound"}]
  /\ lfCount \in [Servers -> 0..FCap] /\ lfRetryIn \in [Servers -> 0..BMax]
  /\ pc \in [Callers -> {"idle", "waitR", "recheck", "get", "waitL"}]
  /\ tgt \in [Callers -> Servers] /\ rres \in [Callers -> {"ok", "err"}]
  /\ cancels \in 0..MaxCancels
  /\ viewAge \in 0..AgeCap /\ rqViewAge \in 0..AgeCap /\ lkAge \in [Servers -> 0..AgeCap]
  /\ anyFailure \in BOOLEAN /\ viol \subseteq {"fresh", "healthy", "notfound", "maxage"}
  /\ ansFresh \in [Callers -> BOOLEAN] /\ busy \in [Callers -> BOOLEAN]

Init ==
  /\ phase = [s \in Servers |-> IF s \in Initial THEN "live" ELSE "none"]
  /\ bornAge = [s \in Servers |-> IF s \in Initial THEN LagCap ELSE 0]
  /\ goneAge = [s \in Servers |-> 0]
  /\ apiUp = TRUE /\ downs = 0
  /\ valid = FALSE /\ snap = {} /\ fetchedAge = MaxAge /\ failures = 0 /\ retryIn = 0
  /\ inflight = FALSE /\ rq = "none" /\ rqElapsed = 0 /\ rqView = {}
  /\ lk = [s \in Servers |-> "none"] /\ lkCur = [s \in Servers |-> FALSE]
  /\ lkReq = [s \in Servers |-> "none"] /\ lkElapsed = [s \in Servers |-> 0]
  /\ lkVal = [s \in Servers |-> "notfound"]
  /\ lfCount = [s \in Servers |-> 0] /\ lfRetryIn = [s \in Servers |-> 0]
  /\ pc = [c \in Callers |-> "idle"] /\ tgt = [c \in Callers |-> NoTgt]
  /\ rres = [c \in Callers |-> "ok"] /\ cancels = 0
  /\ viewAge = AgeCap /\ rqViewAge = 0 /\ lkAge = [s \in Servers |-> 0]
  /\ anyFailure = FALSE /\ viol = {} /\ ansFresh = [c \in Callers |-> FALSE]
  /\ busy = [c \in Callers |-> FALSE]

(* An answer: kind "found", "notfound" or "err"; age is how old hcloud's    *)
(* state behind it is; src "list" (the snapshot), "lookup" (a GET waited    *)
(* for) or "reuse" (a finished GET kept in the map).                       *)
Violations(kind, src, age) ==
  IF kind = "err" THEN {}
  ELSE    (IF age > FreshBound THEN {"fresh"} ELSE {})
       \cup (IF ~anyFailure /\ age > HealthyBound THEN {"healthy"} ELSE {})
       \cup (IF kind = "notfound" /\ src \notin {"lookup", "reuse"} THEN {"notfound"} ELSE {})
       \cup (IF src \in {"list", "reuse"} /\ (~valid \/ fetchedAge >= MaxAge) THEN {"maxage"} ELSE {})

\* What answering does to the ghosts, for a set of callers answered at once.
Answered(cs, kind, src, age) ==
  /\ viol' = viol \cup Violations(kind, src, age)
  /\ ansFresh' = [c \in Callers |->
                    IF c \in cs /\ LiveMode THEN kind /= "err" /\ age <= HealthyBound ELSE ansFresh[c]]

-----------------------------------------------------------------------------
(* Callers *)

\* A transient step; time does not pass while a caller is in one.
Transient(c) == pc[c] \in {"recheck", "get"}

\* Callers that return become idle; their target is reset (it no longer matters).
Return(cs) ==
  /\ pc' = [c \in Callers |-> IF c \in cs THEN "idle" ELSE pc[c]]
  /\ tgt' = [c \in Callers |-> IF c \in cs THEN NoTgt ELSE tgt[c]]

\* ensureFresh (snap:194-216), entered from Get (snap:114).
StartFor(c, s) ==
  IF valid /\ fetchedAge < TTL
    THEN /\ pc' = [pc EXCEPT ![c] = "get"] /\ tgt' = [tgt EXCEPT ![c] = s]
         /\ ansFresh' = [ansFresh EXCEPT ![c] = FALSE]
         /\ UNCHANGED <<snapVars, viol>>
  ELSE IF retryIn > 0
    THEN IF valid /\ fetchedAge < MaxAge
           THEN /\ pc' = [pc EXCEPT ![c] = "get"] /\ tgt' = [tgt EXCEPT ![c] = s]
                /\ ansFresh' = [ansFresh EXCEPT ![c] = FALSE]
                /\ UNCHANGED <<snapVars, viol>>
           ELSE /\ Answered({c}, "err", "none", 0)
                /\ UNCHANGED <<pc, tgt, snapVars>>
  ELSE /\ pc' = [pc EXCEPT ![c] = "waitR"] /\ tgt' = [tgt EXCEPT ![c] = s]
       /\ ansFresh' = [ansFresh EXCEPT ![c] = FALSE]
       /\ IF inflight
            THEN UNCHANGED snapVars
            ELSE /\ inflight' = TRUE /\ rq' = "sent" /\ rqElapsed' = 0 /\ rqView' = {}
                 /\ UNCHANGED <<valid, snap, fetchedAge, failures, retryIn>>
       /\ UNCHANGED viol

Start(c) ==
  /\ pc[c] = "idle" /\ ~busy[c]
  /\ busy' = [busy EXCEPT ![c] = LiveMode]
  /\ \E s \in Servers : phase[s] /= "none" /\ StartFor(c, s)
  /\ UNCHANGED <<hcloud, lkVars, rres, cancels, viewAge, rqViewAge, lkAge, anyFailure>>

Cancel(c) ==
  /\ pc[c] \in {"waitR", "waitL"} /\ cancels < MaxCancels
  /\ cancels' = cancels + 1
  /\ Return({c})
  /\ Answered({c}, "err", "none", 0)
  /\ UNCHANGED <<hcloud, busy, snapVars, lkVars, rres, viewAge, rqViewAge, lkAge, anyFailure>>

\* snap:223-228
Recheck(c) ==
  /\ pc[c] = "recheck"
  /\ rres' = [rres EXCEPT ![c] = "ok"]
  /\ IF rres[c] = "ok" \/ (valid /\ fetchedAge < MaxAge)
       THEN /\ pc' = [pc EXCEPT ![c] = "get"] /\ UNCHANGED <<tgt, viol, ansFresh>>
       ELSE /\ Return({c}) /\ Answered({c}, "err", "none", 0)
  /\ UNCHANGED <<hcloud, busy, snapVars, lkVars, cancels, viewAge, rqViewAge, lkAge, anyFailure>>

\* snap:118-144
Get(c) ==
  /\ pc[c] = "get"
  /\ LET s == tgt[c] IN
     IF s \in snap
       THEN /\ Return({c})
            /\ Answered({c}, "found", "list", viewAge)
            /\ UNCHANGED lkVars
     ELSE CASE lk[s] = "none" /\ lfCount[s] > 0 /\ lfRetryIn[s] > 0 ->
                 /\ Return({c})
                 /\ Answered({c}, "err", "none", 0)
                 /\ UNCHANGED lkVars
            [] lk[s] = "none" /\ ~(lfCount[s] > 0 /\ lfRetryIn[s] > 0) ->
                 /\ lk' = [lk EXCEPT ![s] = "flight"]
                 /\ lkCur' = [lkCur EXCEPT ![s] = TRUE]
                 /\ lkReq' = [lkReq EXCEPT ![s] = "sent"]
                 /\ lkElapsed' = [lkElapsed EXCEPT ![s] = 0]
                 /\ pc' = [pc EXCEPT ![c] = "waitL"]
                 /\ UNCHANGED <<tgt, lkVal, lfCount, lfRetryIn, viol, ansFresh>>
            [] lk[s] = "flight" ->
                 /\ pc' = [pc EXCEPT ![c] = "waitL"]
                 /\ UNCHANGED <<tgt, lkVars, viol, ansFresh>>
            [] lk[s] = "done" ->
                 /\ Return({c})
                 /\ Answered({c}, lkVal[s], "reuse", lkAge[s])
                 /\ UNCHANGED lkVars
  /\ UNCHANGED <<hcloud, busy, snapVars, rres, cancels, viewAge, rqViewAge, lkAge, anyFailure>>

-----------------------------------------------------------------------------
(* The refresh goroutine (snap:243-287) *)

RefreshObserve ==
  /\ rq = "sent" /\ apiUp
  /\ \E d \in 0..Lag :
       /\ rqView' = {s \in Servers : ExistedAgo(s, d)}
       /\ rqViewAge' = d
  /\ rq' = "seen"
  /\ UNCHANGED <<hcloud, busy, valid, snap, fetchedAge, failures, retryIn, inflight, rqElapsed,
                 lkVars, callVars, viewAge, lkAge, anyFailure, viol, ansFresh>>

Waiters == {c \in Callers : pc[c] = "waitR"}

RefreshOk ==
  /\ rq = "seen"
  /\ valid' = TRUE /\ snap' = rqView /\ fetchedAge' = 0 /\ viewAge' = rqViewAge
  /\ failures' = 0 /\ retryIn' = 0 /\ inflight' = FALSE
  /\ rq' = "none" /\ rqElapsed' = 0 /\ rqView' = {} /\ rqViewAge' = 0
  \* gen++: no lookup started before now belongs to the current generation
  /\ lkCur' = [s \in Servers |-> FALSE]
  /\ lk' = [s \in Servers |-> IF lk[s] = "done" THEN "none" ELSE lk[s]]
  /\ lkVal' = [s \in Servers |-> IF lk[s] = "done" THEN "notfound" ELSE lkVal[s]]
  /\ lkAge' = [s \in Servers |-> IF lk[s] = "done" THEN 0 ELSE lkAge[s]]
  \* Failure records of listed IDs are dropped, and those whose retry deadline
  \* passed Idle ago (snap:279-283).  Abstraction: any record past its deadline
  \* may be dropped, which includes the code's choice.
  /\ \E idle \in SUBSET {s \in Servers : lfCount[s] > 0 /\ lfRetryIn[s] = 0} :
       LET drop(s) == s \in rqView \/ s \in idle
       IN /\ lfCount' = [s \in Servers |-> IF drop(s) THEN 0 ELSE lfCount[s]]
          /\ lfRetryIn' = [s \in Servers |-> IF drop(s) THEN 0 ELSE lfRetryIn[s]]
  /\ pc' = [c \in Callers |-> IF c \in Waiters THEN "recheck" ELSE pc[c]]
  /\ rres' = [c \in Callers |-> IF c \in Waiters THEN "ok" ELSE rres[c]]
  /\ UNCHANGED <<hcloud, busy, lkReq, lkElapsed, tgt, cancels, anyFailure, viol, ansFresh>>

RefreshFail ==
  /\ rq \in {"sent", "seen"} /\ ~apiUp
  /\ failures' = Min(failures + 1, FCap)
  /\ retryIn' = Backoff(Min(failures + 1, FCap))
  /\ inflight' = FALSE /\ rq' = "none" /\ rqElapsed' = 0 /\ rqView' = {} /\ rqViewAge' = 0
  /\ anyFailure' = TRUE
  /\ pc' = [c \in Callers |-> IF c \in Waiters THEN "recheck" ELSE pc[c]]
  /\ rres' = [c \in Callers |-> IF c \in Waiters THEN "err" ELSE rres[c]]
  /\ UNCHANGED <<hcloud, busy, valid, snap, fetchedAge, lkVars, tgt, cancels, viewAge, lkAge, viol, ansFresh>>

-----------------------------------------------------------------------------
(* Lookup goroutines (snap:160-189) *)

LookupObserve(s) ==
  /\ lkReq[s] = "sent" /\ apiUp
  /\ lkReq' = [lkReq EXCEPT ![s] = "seen"]
  /\ lkVal' = [lkVal EXCEPT ![s] = IF phase[s] = "live" THEN "found" ELSE "notfound"]
  /\ lkAge' = [lkAge EXCEPT ![s] = 0]
  /\ UNCHANGED <<hcloud, busy, snapVars, lk, lkCur, lkElapsed, lfCount, lfRetryIn,
                 callVars, viewAge, rqViewAge, anyFailure, viol, ansFresh>>

LWaiters(s) == {c \in Callers : pc[c] = "waitL" /\ tgt[c] = s}

LookupOk(s) ==
  /\ lkReq[s] = "seen"
  /\ lkReq' = [lkReq EXCEPT ![s] = "none"]
  /\ lkElapsed' = [lkElapsed EXCEPT ![s] = 0]
  /\ lk' = [lk EXCEPT ![s] = IF lkCur[s] THEN "done" ELSE "none"]
  /\ lkVal' = [lkVal EXCEPT ![s] = IF lkCur[s] THEN lkVal[s] ELSE "notfound"]
  /\ lkAge' = [lkAge EXCEPT ![s] = IF lkCur[s] THEN lkAge[s] ELSE 0]
  /\ lfCount' = [lfCount EXCEPT ![s] = 0]
  /\ lfRetryIn' = [lfRetryIn EXCEPT ![s] = 0]
  /\ Return(LWaiters(s))
  /\ Answered(LWaiters(s), lkVal[s], "lookup", lkAge[s])
  /\ UNCHANGED <<hcloud, busy, snapVars, lkCur, rres, cancels, viewAge, rqViewAge, anyFailure>>

LookupFail(s) ==
  /\ lkReq[s] \in {"sent", "seen"} /\ ~apiUp
  /\ lkReq' = [lkReq EXCEPT ![s] = "none"]
  /\ lkElapsed' = [lkElapsed EXCEPT ![s] = 0]
  /\ lk' = [lk EXCEPT ![s] = "none"]
  /\ lkVal' = [lkVal EXCEPT ![s] = "notfound"]
  /\ lkAge' = [lkAge EXCEPT ![s] = 0]
  /\ lfCount' = [lfCount EXCEPT ![s] = Min(lfCount[s] + 1, FCap)]
  /\ lfRetryIn' = [lfRetryIn EXCEPT ![s] = Backoff(Min(lfCount[s] + 1, FCap))]
  /\ anyFailure' = TRUE
  /\ Return(LWaiters(s))
  /\ Answered(LWaiters(s), "err", "none", 0)
  /\ UNCHANGED <<hcloud, busy, snapVars, lkCur, rres, cancels, viewAge, rqViewAge>>

-----------------------------------------------------------------------------
(* Time and environment *)

Inc(x, cap) == Min(x + 1, cap)
Dec(x) == IF x > 0 THEN x - 1 ELSE 0

Tick ==
  /\ \A c \in Callers : ~Transient(c)
  /\ rq /= "none" => rqElapsed < RT
  /\ \A s \in Servers : lkReq[s] /= "none" => lkElapsed[s] < RT
  /\ bornAge' = [s \in Servers |-> IF phase[s] = "none" THEN 0 ELSE Inc(bornAge[s], LagCap)]
  /\ goneAge' = [s \in Servers |-> IF phase[s] = "gone" THEN Inc(goneAge[s], LagCap) ELSE 0]
  /\ fetchedAge' = Inc(fetchedAge, MaxAge)
  /\ viewAge' = IF valid THEN Inc(viewAge, AgeCap) ELSE viewAge
  /\ retryIn' = Dec(retryIn)
  /\ rqElapsed' = IF rq = "none" THEN 0 ELSE rqElapsed + 1
  /\ rqViewAge' = IF rq = "seen" THEN Inc(rqViewAge, AgeCap) ELSE 0
  /\ lkElapsed' = [s \in Servers |-> IF lkReq[s] = "none" THEN 0 ELSE lkElapsed[s] + 1]
  /\ lkAge' = [s \in Servers |-> IF lkReq[s] = "seen" \/ lk[s] = "done"
                                   THEN Inc(lkAge[s], AgeCap) ELSE 0]
  /\ lfRetryIn' = [s \in Servers |-> Dec(lfRetryIn[s])]
  /\ busy' = [c \in Callers |-> FALSE]
  /\ UNCHANGED <<phase, apiUp, downs, valid, snap, failures, inflight, rq, rqView,
                 lk, lkCur, lkReq, lkVal, lfCount, callVars, anyFailure, viol, ansFresh>>

Create(s) ==
  /\ phase[s] = "none"
  /\ phase' = [phase EXCEPT ![s] = "live"] /\ bornAge' = [bornAge EXCEPT ![s] = 0]
  /\ UNCHANGED <<goneAge, apiUp, downs, snapVars, lkVars, callVars, ghosts>>

Delete(s) ==
  /\ phase[s] = "live"
  /\ phase' = [phase EXCEPT ![s] = "gone"] /\ goneAge' = [goneAge EXCEPT ![s] = 0]
  /\ UNCHANGED <<bornAge, apiUp, downs, snapVars, lkVars, callVars, ghosts>>

Down ==
  /\ apiUp /\ downs < MaxDowns
  /\ apiUp' = FALSE /\ downs' = downs + 1
  /\ UNCHANGED <<phase, bornAge, goneAge, snapVars, lkVars, callVars, ghosts>>

Up ==
  /\ ~apiUp /\ apiUp' = TRUE
  /\ UNCHANGED <<phase, bornAge, goneAge, downs, snapVars, lkVars, callVars, ghosts>>

Next ==
  \/ \E c \in Callers : Start(c) \/ Cancel(c) \/ Recheck(c) \/ Get(c)
  \/ RefreshObserve \/ RefreshOk \/ RefreshFail
  \/ \E s \in Servers : LookupObserve(s) \/ LookupOk(s) \/ LookupFail(s)
  \/ Tick
  \/ \E s \in Servers : Create(s) \/ Delete(s)
  \/ Down \/ Up

Fairness ==
  /\ SF_vars(Tick)
  /\ WF_vars(RefreshObserve) /\ WF_vars(RefreshOk) /\ WF_vars(RefreshFail)
  /\ \A s \in Servers : WF_vars(LookupObserve(s)) /\ WF_vars(LookupOk(s)) /\ WF_vars(LookupFail(s))
  /\ WF_vars(Up)
  /\ \A c \in Callers : WF_vars(Start(c)) /\ WF_vars(Recheck(c)) /\ WF_vars(Get(c))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* Properties *)

\* Freshness: every server or "not found" answer reflects hcloud as seen at
\* most FreshBound ticks earlier, and at most HealthyBound ticks earlier while
\* no request has failed.
Fresh   == "fresh" \notin viol
Healthy == "healthy" \notin viol

\* "Not found" only comes from a live GET that saw the server absent, never from
\* a list (failed, lagging or empty).
NotFoundOnlyFromGet == "notfound" \notin viol

\* Nothing is answered from a snapshot that does not exist or is MaxAge old.
NoAnswerPastMaxAge == "maxage" \notin viol

\* A finished lookup kept for reuse started after the latest successful refresh.
NoStaleLookupReuse == \A s \in Servers : lk[s] = "done" => lkCur[s]

\* One list in flight, one GET per ID in flight: a GET exists exactly while
\* its ID's map entry says so.
OneGetPerID == \A s \in Servers : (lk[s] = "flight") <=> (lkReq[s] /= "none")
OneList     == (rq /= "none") <=> inflight

Safety == Fresh /\ Healthy /\ NotFoundOnlyFromGet /\ NoAnswerPastMaxAge
            /\ NoStaleLookupReuse /\ OneGetPerID /\ OneList

\* Action properties
\* A valid snapshot is never lost, and only a successful list changes it.
SnapshotOnlyFromSuccess ==
  [][ /\ (valid => valid')
      /\ (snap' /= snap \/ (valid' /\ ~valid)) => (rq = "seen" /\ rq' = "none" /\ failures' = 0)
    ]_vars

\* No list request while the snapshot is fresh or before retryAt; no GET for an
\* ID before its retryAt or for an ID the snapshot lists.
RequestsOnlyWhenDue ==
  [][ /\ (rq = "none" /\ rq' = "sent") => (retryIn = 0 /\ ~(valid /\ fetchedAge < TTL))
      /\ \A s \in Servers :
           (lkReq[s] = "none" /\ lkReq'[s] = "sent") =>
              (s \notin snap /\ (lfCount[s] = 0 \/ lfRetryIn[s] = 0))
    ]_vars

\* Liveness
\* Every waiting check returns (whoever else cancels).
WaitersReturn == \A c \in Callers : (pc[c] \in {"waitR", "waitL"}) ~> (pc[c] = "idle")

\* Once outages are over, checks keep getting answers within HealthyBound.
EventuallyFresh == []<>(\E c \in Callers : ansFresh[c])

\* Callers are interchangeable (safety checks only).
CallerSym == Permutations(Callers)

=============================================================================
