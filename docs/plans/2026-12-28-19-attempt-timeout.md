# Attempt timeout and member health

**Goal:** A member that accepts a request and then stays silent must not hold the request until it dies. The next
member takes over in time, and a member that is slow most of the time stops being asked first.

**Why it hung.** Silence is not an error, so no fallback ran. A non-streamed attempt had only the front door's own
request timeout (600 s), and the chain cap (`REMORA_CHAIN_HEADER_TIMEOUT`, 300 s) cancels the whole request instead of
moving on. Some providers also send status 200 and whitespace early and the answer much later, so a limit on the
response headers cannot see it. The row ends as cancelled, so cooling never learned about it either.

**Design.** Three rules, one job each.

1. **A deadline saves the current request.** `attempt_timeout_seconds` on an alias, off by default. Every attempt but
   the last has that long for its first output: a stream's first token, or the whole answer. The front door had this for
   streams (`ttft_timeout_ms` on a rule target); one fork commit extends it to non-streamed attempts.
2. **Health saves the next requests.** Under half of the last 20 attempts on time (10 minutes, at least 5) takes the
   member out of the chain of every alias that sets a deadline. It gets one real request again after 1 minute, then after
   twice as long up to 10. That request goes through a rule of its own, so it has the same deadline and the live members
   as fallbacks. The first answer on time brings the member back.
3. **Price only orders the live members.** The `cost` strategy does not change.

**Decisions.**

- A missed deadline does not count for the circuit breaker (5 failures in 60 s). At a high request rate that count
  would throw out a member that answers 90 % of its requests in time.
- Health is separate from cooling. A caller without a deadline still wants a slow answer, so its aliases keep the
  member, and a direct `<provider>/<model>` call is never refused for it.
- The verdict comes from the request log, which has one row per attempt. The proxy does not have to work out whether
  the retried member or a fallback served the client.
- Each deadline is judged on its own. A member can be too slow for 10 s and on time for 60 s, so one alias's misses must
  not take it out of another alias's chain.
- Transcription aliases take no deadline: speech jobs run for many minutes.
- Not built: hedged requests, a deadline learned from traffic, health kept across a restart.

**Checked.** A replay of 1,488 logged requests from three days, 30 s deadline: answered within 60 s went from 81.5 % to
98.8 %, and the mean from 29 s to 17 s.

**Limits.** A WebSocket session never carries the retry of a slow member, so a member whose retry nobody carried for 10
minutes returns by itself. The sum of the deadlines must stay under the
chain cap. The provider may bill an attempt that was cut off.
