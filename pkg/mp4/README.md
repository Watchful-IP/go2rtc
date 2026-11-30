## Fragmented MP4

```
ffmpeg -i "rtsp://..." -movflags +frag_keyframe+separate_moof+default_base_moof+empty_moov -frag_duration 1 -c copy -t 5 sample.mp4
```

- movflags frag_keyframe 
  Start a new fragment at each video keyframe.
- frag_duration duration
  Create fragments that are duration microseconds long.
- movflags separate_moof
  Write a separate moof (movie fragment) atom for each track.
- movflags default_base_moof
  Similarly to the omit_tfhd_offset, this flag avoids writing the absolute base_data_offset field in tfhd atoms, but does so by using the new default-base-is-moof flag instead.

https://ffmpeg.org/ffmpeg-formats.html#Options-13

## Fragmented MP4 over HTTP

**Watchful fork.** An HTTP source answering `video/mp4` is sniffed before it is read. A
moov with mvex, or a stream that starts with `styp`/`sidx`/`moof`, is a fragmented stream
and `FragmentedProducer` reads it box by box as it arrives, with no spooling and no byte
ranges. Any other MP4 stays a progressive file (`FileProducer`).

- moov → `Demuxer.Probe`; each moof and the boxes up to its mdat → `Demuxer.Demux`.
  `styp`, `sidx`, `emsg`, `prft`, `free`, `mfra` and other boxes are skipped.
- A later moov is a discontinuity when its tracks are compatible and an error otherwise.
  A fragment of a track it cannot play (an unsupported audio codec) is skipped.
- Live: paced to real time by the shared `Timeline` (also `pkg/hls`'s), ends with EOF at
  the end of the body, and is reconnected like any live source.
- `#playback`: finite and lossless, and read as fast as its consumers take it. It is not
  paced, because a recording server can drop a reader that waits out real time.
- A stream that sends nothing for 30 s has stalled and fails.

### Compatibility

`TestFragmentedLayoutsAgainstFFprobe` (needs ffmpeg) streams every layout below through the
reader and checks each packet against ffprobe: payload, decode time, composition offset, and
where each track starts relative to the source.

- Layouts: `empty_moov` with or without `default_base_moof` (absolute tfhd base offsets are
  taken from the moof's position in the stream), `separate_moof`, `omit_tfhd_offset`,
  `frag_every_frame`, fragments that don't start on keyframes, `cmaf`, `global_sidx`,
  64-bit decode times, a first fragment kept in the moov's own sample tables
  (`frag_keyframe` without `empty_moov`), Smooth Streaming (`ismv`), and go2rtc's own
  `stream.mp4`.
- Video: H.264 (`avc1`, `avc3`) and H.265 (`hvc1`, `hev1`), B-frames with positive or
  negative composition offsets. Negative offsets are lifted to zero with decode times moved
  that much earlier, as an edit list would have it; a track that would then start before
  zero starts at zero and plays that much late.
- Audio: AAC-LC, MP3, G.711 A-law and µ-law, Opus. Another audio codec (FLAC, AC-3) drops
  that track. Another video codec (MPEG-4 Part 2, MJPEG) fails the stream with
  "requires ffmpeg" rather than leaving it audio only.
- One track per moof (Smooth Streaming, `separate_moof`, Nx Witness): the opening fragments
  are read together until every track has one, so the stream starts at the earliest track;
  a track that never sends holds it back by at most a second.
- Smooth Streaming `tfxd` is ffmpeg's first-sample presentation time, so the decode time is
  that less the first composition offset. ffprobe ignores `tfxd`. A negative `tfxd`
  (AAC priming) starts the track at zero.
- A sample that starts inside the one before (a duration the muxer had to guess) plays on;
  only a sample starting before the previous one is a jump back.

### Nx Witness `media.mp4`

Captured from lab Nx Cloud systems on 2026-11-30 (6.0.2.40414, 6.1.1.42624, 6.1.2.42622
live, 6.1.2.42921 archive), live and archive (`positionMs`/`endPositionMs`), H.264 and H.265:

| | 6.0.2 | 6.1.1 | 6.1.2 |
|---|---|---|---|
| Muxer | Lavf58.76.100 (ismv) | Lavf61.1.100 (ismv) | Lavf61.1.100 (ismv) |
| Boxes | `ftyp isml/piff`, `moov` (mvex), `moof`+`mdat` per track per ~1 s keyframe, `mfra` at the end of archive | same | same |
| Fragment time | PIFF `tfxd` uuid box, no `tfdt`; 100 ns timescale; starts at 0.1 s | same | same, and `moov/udta/©cmt` JSON has `startTimeMs` (epoch) |
| Video | H.264/H.265 passed through, parameter sets in band, no composition offsets | same | same |
| Audio | none seen | none seen | live MP3 (`mp4a`, OTI 0x69, 16 kHz mono); none in archive |
| Archive gaps | kept as one long frame (3.5 s, 15 s, 30 s seen) | ≤ ~5 s kept as a long frame, ≥ ~6.7 s closed up | same as 6.1.1 |
| Archive end | at `endPositionMs`; final frame has no duration | same | same |
| Archive speed | 7–20× real time through the relay | same | same |
| Stalled reader | dropped after 10–20 s | survives 120 s | survives 120 s |

Things this reader handles because of Nx: `tfxd` in place of `tfdt`, a final sample without
a duration (it lasts as long as the one before), MP3 in `mp4a`, and MP3 frames 100 ns long
(they last one tick of the 16 kHz clock). Asking 6.1.2 for a `resolution=` it must
transcode to gives MPEG-4 Part 2 video, which is refused as needing ffmpeg; 6.0 and 6.1.1
transcode to H.264/H.265. The relay
needs `Authorization: Bearer` (`#header=Authorization: Bearer …`): a cloud token in
`bearer_token=` alone is refused with 401.

## HEVC

| Browser     | avc1 | hvc1 | hev1 |
|-------------|------|------|------|
 | Mac Chrome  | +    | -    | +    |
 | Mac Safari  | +    | +    | -    |
 | iOS 15?     | +    | +    | -    |
 | Mac Firefox | +    | -    | -    |
 | iOS 12      | +    | -    | -    |
 | Android 13  | +    | -    | -    |

## Useful links

- https://stackoverflow.com/questions/63468587/what-hevc-codec-tag-to-use-with-fmp4-hvc1-or-hev1
- https://stackoverflow.com/questions/32152090/encode-h265-to-hvc1-codec
- https://jellyfin.org/docs/general/clients/codec-support.html
- https://github.com/StaZhu/enable-chromium-hevc-hardware-decoding
- https://developer.mozilla.org/ru/docs/Web/Media/Formats/codecs_parameter
- https://gstreamer-devel.narkive.com/rhkUolp2/rtp-dts-pts-result-in-varying-mp4-frame-durations
