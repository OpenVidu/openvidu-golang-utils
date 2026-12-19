# openvidu-golang-utils

Shared common functionality for Golang projects.

## monitor

Measures the idle CPUs of the whole host, not only of the process or its container, once a
second:

```go
m := monitor.NewMonitor(monitor.WithLogger(logger))
m.Start()
defer m.Stop()

idle := m.GetHostCpuIdle() // from 0 to runtime.NumCPU()
```

It is the measurement of LiveKit's `node_stats.host_cpu`: the share of idle time of the host
over the last second, times the CPUs that the process can use. Until the first measurement,
a second after `Start`, every CPU counts as idle. The counters come from
[go-osstat](https://github.com/mackerelio/go-osstat): `/proc/stat` on Linux, and macOS with cgo.

Used by [OpenVidu's fork of egress](https://github.com/OpenVidu/egress), whose
`openvidu.use_global_cpu_monitoring` admits recordings by the idle CPUs of the host.
openvidu-livekit used it too until it moved to LiveKit's `node_stats.host_cpu`.
