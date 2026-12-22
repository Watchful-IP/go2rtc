# Watchful fork of go2rtc

Watchful.Streaming runs go2rtc as a loopback sidecar (RTSP/HLS/MP4 in, fMP4
over WebSocket out). Upstream review has slowed (v1.9.15 in October 2026 was the
first release since January, roughly 180 open PRs), so this fork carries the fixes we need ahead of
upstream and picks up community reliability and compatibility patches.

Remote naming below: `upstream` = AlexxIT/go2rtc, `origin` = Watchful-IP/go2rtc.

## Branches

- `master` — pristine mirror of upstream master. Never commit here. Sync with
  GitHub's "Sync fork" button or `git push origin upstream/master:master`.
- `watchful` — default branch and what ships. Latest upstream **release tag**
  merged in, plus carried patches. Its history is never rewritten.
  `git log --no-merges v1.9.15..watchful` lists the fork's commits and
  `git diff v1.9.15 watchful` is the full diff against upstream.
- `jmw/*` — branches behind PRs opened against upstream.

## Carried patches

| Commit | Upstream | Why |
|---|---|---|
| h265: filter malformed SEI and opt in to conservative recovery | fork-only | Uniview malformed metadata and complete-marked frames immediately preceding RTP loss cause hardware decode failures |
| Fix H265 RTP recovery after packet loss | [#2479](https://github.com/AlexxIT/go2rtc/pull/2479) (ours, open) | Corrupt HEVC after loss until next keyframe |
| h265: drop reserved NAL types before the sequence check | fork-only; fold into #2479 | Uniview NVRs insert a 407-byte type-10 packet between pictures and reuse its sequence number, so #2479 saw loss every ~200 ms and held H.265 live until the next keyframe |
| h265: drop empty RTP packets before the sequence check | fork-only; fold into #2479 | Hikvision NVR playback (HIK Media Server V4.50.000) wraps each keyframe in empty packets numbered from their own counter, so #2479 saw loss after every IDR and recorded H.265 played one picture per GOP |
| ffmpeg: skip TLS certificate checks on FFmpeg 9 | fork-only | The static FFmpeg 9 build verifies certificates by default and FFmpeg 8 did not. Camera certificates are self-signed and EdgeLink sources are dialled at `127.0.0.1`, so every https/rtsps source failed with `certificate verify failed`. rtmps is left out: our build's librtmp doesn't verify and rejects the option |
| h265: de-aggregate RFC 7798 Aggregation Packets | [#2296](https://github.com/AlexxIT/go2rtc/pull/2296) | `ffmpeg:` sources emit APs for VPS/SPS/PPS |
| h265: guard RepairAVCC against truncated AVCC | [#2419](https://github.com/AlexxIT/go2rtc/pull/2419) | Panic on empty packet kills the sidecar |
| h265: bounds safety in hvcC parsing (mpeg4.go hunk only) | [#2191](https://github.com/AlexxIT/go2rtc/pull/2191) | Panic on short hvcC from MP4/HLS sources |
| h264: wait for a partition head before depayloading | [#2380](https://github.com/AlexxIT/go2rtc/pull/2380) | Mid-NAL attach emits an undecodable keyframe |
| h264: bounds guards in GetFmtpLine | [#2193](https://github.com/AlexxIT/go2rtc/pull/2193) | Panic on malformed SPS |
| core: WriteBuffer close race | [#2339](https://github.com/AlexxIT/go2rtc/pull/2339) | Late writes into recycled http writer panic |
| mp4: guard zero timeScale | [#2192](https://github.com/AlexxIT/go2rtc/pull/2192) | +Inf timestamps from bad MP4 sources |
| tcp: Content-Length parse error handling | [#2265](https://github.com/AlexxIT/go2rtc/pull/2265) | Malformed RTSP response wedged the reader |
| tcp: RSA CBC cipher suites for older Axis | [#2383](https://github.com/AlexxIT/go2rtc/pull/2383) | rtsps to older Axis firmware fails TLS |
| tcp: RFC 7616 digest auth (SHA-256, qop) | [#2451](https://github.com/AlexxIT/go2rtc/pull/2451) | Newer Hikvision/Axis firmware rejects MD5-only |
| h265: route AP truncation through loss-recovery reset | fork-only | Keeps #2296 consistent with #2479 |
| creds: fix userinfo tests left stale by v1.9.15 | fork-only | Upstream #2051 moved `StripUserinfo` into `creds.SecretString` but left `pkg/core`'s test calling the removed function and `TestString` expecting `***:***` |
| Native fMP4/CMAF HLS ingest | fork-only, W-963 | H.264/HEVC/AAC, AES-128, bounded multi-track demuxing; [evidence and limits](pkg/hls/README.md) |
| streams: lock the API map access | streams half of [#2444](https://github.com/AlexxIT/go2rtc/pull/2444) | Concurrent `DELETE /api/streams` crashed the process (`concurrent map writes`); upstream closed the PR over its unrelated `app.Info` half |
| mp4: JPEG track on `stream.mp4?video=jpeg` | fork-only | Multipart JPEG output drops frame timestamps, so a lagging recorder stamped stale frames on arrival and stored slow motion. The fMP4 track keeps each frame's source clock (receive time for multipart, RTP clock for RTP JPEG), including gaps over one second and source clock resets |
| streams: make-before-break source swap (`PATCH /api/streams?name=…&src=…&swap=1`, `&break=1` for single-connection sources) | fork-only | One camera connection shared by every viewer, relay and recorder must be replaceable (credential refresh, owner pod moving) without dropping them. The new source is dialled while the old one serves; consumers move on its first keyframe, at the end of the old picture, then the old connection stops. Receivers now read their child list under its lock, which consumers joining a live stream already raced on |
| Playback sources (`#playback`) | fork-only | Recorder playback (RTSP, recorded HLS, `ffmpeg:` inputs) was treated as live: at its end go2rtc dialled it again and replayed the start into the recording. A `#playback` source ends its stream instead, with lossless tracks; recorded HLS starts at its first segment and keeps gaps. [Details](internal/streams/README.md#playback-sources) |
| Native Milestone XProtect source (`milestone://`) | fork-only | Live and recorded playback straight from the Recording Server over ImageServer, without the Mobile Server, extra streams or transcoding; B-frame reordering and recorder-side JPEG for codecs browsers cannot show. [Details](pkg/milestone/README.md) |
| Fragmented MP4 over HTTP | fork-only | Nx Witness serves live and archive as an endless or chunked fragmented `media.mp4` (Smooth Streaming: `tfxd` times, MP3 audio), which the progressive reader spooled for 30 s and then rejected, so the recorder read Nx with its own ffmpeg. Fragmented responses are now read box by box as they arrive; `#playback` reads them once, losslessly and unpaced. [Details](pkg/mp4/README.md#fragmented-mp4-over-http) |
| streams: `Play` stops the source it could not hand on | fork-only; upstream candidate | `POST /api/streams?dst=…` (two-way audio, TTS) opened its source, then returned `can't find consumer` without stopping it when no destination matched, leaving the source's connection (and a fragmented MP4 reader's goroutine) open; a source that failed to open likewise left the destination it had dialled open |
| tcp, hls: isolate verified and `httpx` TLS pools, preserve SNI and handshake timeouts | fork-only | Verified `https://` and verification-skipped (`httpx://` / IP) requests previously shared one unsynchronized `http.Transport`, could leak skip-verify across cross-origin redirects, omitted SNI, lacked context-bound TLS handshake timeouts, and `pkg/hls` created a separate client that failed self-signed `httpx://` segments |
| ffmpeg: select `http/playback` input template for `#playback` HTTP sources | fork-only | Live `ffmpeg.http` templates carry `-re` and `-fflags nobuffer` for live HLS pacing, which throttled recorded `ffmpeg:http(s)://...#playback` sources to 1x real time; `#playback` now selects `http/playback` (`-i {input}`) unless `#input=` overrides it |
| h265: split slices packed into one NAL unit | fork-only; upstream candidate | Dahua cameras send every slice of a picture in one unit with `00 00 00 01` between them. Forwarded under one length prefix, it failed on the first frame in Firefox on macOS (`MEDIA_ERR_DECODE`, VideoToolbox -12909) |

## Adding a patch

```bash
git fetch upstream pull/NNNN/head:pr-NNNN
git diff $(git merge-base pr-NNNN upstream/master) pr-NNNN | git apply --3way
git commit --author="$(git log -1 --format='%an <%ae>' pr-NNNN)" \
  -m "Cherry-pick upstream #NNNN: <PR title>" \
  -m "Upstream: https://github.com/AlexxIT/go2rtc/pull/NNNN"
```

Add a row to the table above. Good candidates fix panics, leaks, or parsing
on the RTSP → fMP4 path, preserve default behaviour, and come with tests.
Skip vendor sources we don't run (Xiaomi, Nest, HomeKit, Wyze, WebRTC).

## Merging a new upstream release

```bash
git fetch upstream --tags
git switch -c jmw/merge-upstream-X.Y.Z origin/watchful
git merge --no-ff vX.Y.Z -m "Merge upstream vX.Y.Z"
```

Merge release tags, not upstream `master`. Where upstream has absorbed a
carried patch, take upstream's side and remove its row from the table.
Describe each conflict resolution in the merge commit message, re-run the CI
test set, and open a PR against `watchful`. Then release.

## Releasing

1. Set `app.Version` in `main.go` to `X.Y.Z-watchful.N` (tag builds stamp
   this exactly; branch builds append `+dev.<sha>`).
2. Tag `vX.Y.Z-watchful.N` on `watchful` and push the tag. The
   `watchful-release` workflow pushes
   `us-docker.pkg.dev/watchful-global/watchful-docker-public/go2rtc:X.Y.Z-watchful.N`
   for linux/amd64 and arm64. Every push to `watchful` also refreshes the
   `:watchful` tag for local use only. The registry is public (anonymous pull);
   the workflow authenticates through the `GCP_WORKLOAD_IDENTITY_PROVIDER` and
   `GCP_SERVICE_ACCOUNT_EMAIL` repo secrets (Infrastructure `global/wif.tf`,
   `github-go2rtc-ci`). To rebuild an existing tag with the current workflow:
   `gh workflow run watchful-release.yml --ref watchful -f ref=vX.Y.Z-watchful.N`.
3. Bump consumers: `charts/watchful-core/values.yaml` (`streaming.go2rtc.image`),
   per-environment overrides in `deployment-config`, `Watchful/src/docker-compose.yml`,
   and `ihub/apps/cli/src/commands/stream-diagnostics/playback-contract.ts`.

## Reviewed but not carried

- [#1924](https://github.com/AlexxIT/go2rtc/pull/1924) codec params from first
  keyframe. Fixes MSE aspect ratio when SPS/PPS are missing from DESCRIBE (the
  reason UniFi sources are wrapped in `ffmpeg:`), but mutates the shared codec
  without synchronisation. Needs a live UniFi test before carrying.
- [#2409](https://github.com/AlexxIT/go2rtc/pull/2409) GET_PARAMETER keepalive
  and [#2440](https://github.com/AlexxIT/go2rtc/pull/2440) handshake timeout.
  Opt-in query params; carry once `Go2RtcSourceBuilder` can set them.
- [#2327](https://github.com/AlexxIT/go2rtc/pull/2327) /
  [#2427](https://github.com/AlexxIT/go2rtc/pull/2427) keyframe-handler leaks.
  Only affect `frame.jpeg` and `stream.mp4`, which Watchful.Streaming doesn't call.
- [#2455](https://github.com/AlexxIT/go2rtc/pull/2455) credential redaction.
  Still a draft. v1.9.15 already strips URL userinfo in `creds.SecretString`
  (#2051); check what #2455 adds beyond that before carrying.
- [#2253](https://github.com/AlexxIT/go2rtc/pull/2253) hvc1 sample entry. Same
  change as our closed #2464; did not fix DSS playback.
- [#1943](https://github.com/AlexxIT/go2rtc/pull/1943) RTSP timestamp reset on
  reconnect. Tapo-specific heuristic with a per-packet lock.
