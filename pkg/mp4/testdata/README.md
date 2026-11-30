# Synthetic fMP4 fixtures

Generated with FFmpeg 8.1.2. The video is `testsrc2`; audio is a 440 Hz sine wave.
No customer footage, credentials, or downloaded media is included. The JSON
packet oracles were generated independently by ffprobe. Tests do not need
FFmpeg except the optional decoded-frame round-trip check.

Run from the repository root:

```sh
ffmpeg -y -f lavfi -i testsrc2=size=128x96:rate=10 \
  -f lavfi -i sine=frequency=440:sample_rate=48000 -t 1.1 \
  -c:v libx264 -preset ultrafast -g 10 -bf 2 -c:a aac -b:a 32k \
  -movflags empty_moov+default_base_moof -frag_duration 100000 \
  pkg/mp4/testdata/h264.mp4
ffmpeg -y -f lavfi -i testsrc2=size=128x96:rate=10 \
  -f lavfi -i sine=frequency=440:sample_rate=48000 -t 1.1 \
  -c:v libx265 -preset ultrafast -x265-params log-level=error:pools=1 \
  -tag:v hvc1 -g 10 -bf 0 -c:a aac -b:a 32k \
  -movflags empty_moov+default_base_moof -frag_duration 100000 \
  pkg/mp4/testdata/h265.mp4
for codec in h264 h265; do
  ffprobe -v error -show_packets -show_streams -show_data_hash sha256 \
    -show_entries packet=stream_index,dts,pts,duration,size,data_hash:stream=index,id,time_base,codec_name \
    -of json=compact=1 "pkg/mp4/testdata/$codec.mp4" > "pkg/mp4/testdata/$codec.json"
done
ffmpeg -y -i pkg/mp4/testdata/h264.mp4 -c copy -f mpegts pkg/mp4/testdata/h264.ts
```

The H.264 fixture includes B frames with positive composition offsets. Hand-built
unit fixtures cover signed data offsets, explicit and implicit bases, multiple
runs, inherited defaults, extended box sizes, malformed data, and long timelines.

## Progressive input fixtures

Remux the synthetic elementary streams into tail-index and fast-start files.
Disable edit lists so that the fixture's sample timeline is fully representable
without trimming; separate table mutation tests exercise supported/rejected edits.

```sh
ffmpeg -y -i pkg/mp4/testdata/h264.mp4 -c copy -use_editlist 0 pkg/mp4/testdata/progressive.mp4
ffmpeg -y -i pkg/mp4/testdata/progressive.mp4 -c copy -use_editlist 0 -movflags +faststart pkg/mp4/testdata/progressive-fast.mp4
ffmpeg -y -i pkg/mp4/testdata/h265.mp4 -c copy -use_editlist 0 pkg/mp4/testdata/progressive-hevc.mp4
for name in progressive progressive-hevc; do
  ffprobe -v error -show_packets -show_streams -show_data_hash sha256 \
    -show_entries packet=stream_index,dts,pts,duration,size,data_hash:stream=index,id,time_base,codec_name \
    -of json=compact=1 "pkg/mp4/testdata/$name.mp4" > "pkg/mp4/testdata/$name.json"
done
```

## Smooth Streaming (PIFF) fixture

`piff.mp4` is laid out like Nx Witness `media.mp4`: ffmpeg's ismv muxer, `tfxd` fragment
times instead of `tfdt`, one track per moof, H.265 `hev1` with in-band parameter sets and
MP3 audio, both on a 100 ns timescale.

```sh
ffmpeg -y -f lavfi -i testsrc2=size=128x96:rate=10 \
  -f lavfi -i sine=frequency=440:sample_rate=16000 -t 1.5 \
  -c:v libx265 -preset ultrafast -x265-params log-level=error:pools=1 \
  -tag:v hev1 -g 10 -bf 0 -c:a libmp3lame -b:a 32k -ar 16000 -ac 1 \
  -avoid_negative_ts make_zero -f ismv pkg/mp4/testdata/piff.mp4
ffprobe -v error -show_packets -show_streams -show_data_hash sha256 \
  -show_entries packet=stream_index,dts,pts,duration,size,data_hash:stream=index,id,time_base,codec_name \
  -of json=compact=1 pkg/mp4/testdata/piff.mp4 > pkg/mp4/testdata/piff.json
```
