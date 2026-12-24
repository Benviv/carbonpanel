---
type: Decision
title: Public Docker log demultiplexer
description: Downstream consumers can decode Docker log frames independently of the Panel RPC package.
status: stable
owners: [oss-runtime]
code_refs: [pkg/dockerlogs, pkg/logger/demux.go]
sources:
  - title: Shared file, archive and log primitives
    resource: https://carbonpanel.atlassian.net/browse/OSS-288
---

The package `pkg/dockerlogs` owns `CopyDockerLogs`, decoding Docker
multiplexed frames with a fixed streaming buffer bounded by `MaxFrameBytes`
(no Panel protobuf or Moby `stdcopy` dependency). Truncated headers or
payloads return `io.ErrUnexpectedEOF`; passing one writer for both streams
preserves frame order.

The existing `pkg/logger.CopyDockerLogs` forwards to the same decoder.
Panel's `LogStreamer` and its callers keep their typed log entries.
