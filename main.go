package main

import (
    "encoding/json"
    "fmt"
    "net/http"
    "os"
    "path/filepath"
    "sort"
    "strconv"
    "strings"
    "sync"
    "time"
)

// SystemStats will hold our aggregated system data.
type SystemStats struct {
    Processes []ProcessInfo `json:"processes"`
}

// ProcessInfo holds simplified process data for the frontend.
// The Pid field has been removed to exclude it from the JSON output.
type ProcessInfo struct {
    Name string  `json:"name"`
    CPU  float64 `json:"cpu_percent"`
    Mem  float64 `json:"mem_percent"`
}

// A struct to hold the previous CPU stats for calculation.
type cpuTimes struct {
    User, System, Total uint64
}

// Global variables to store the latest stats and the previous state.
var (
    latestStats sync.Map
    mutex       sync.RWMutex
    // lastCPUTimes and lastProcessCPUTimes will store data from the previous
    // update cycle to calculate the percentage change.
    lastCPUTimes        cpuTimes
    lastProcessCPUTimes map[int32]cpuTimes
)

func init() {
    // Initialize the last process CPU times map.
    lastProcessCPUTimes = make(map[int32]cpuTimes)
}

// getJiffies reads /proc/stat to get the total CPU jiffies.
func getJiffies() (cpuTimes, error) {
    data, err := os.ReadFile("/proc/stat")
    if err != nil {
        return cpuTimes{}, err
    }
    lines := strings.Split(string(data), "\n")
    if len(lines) == 0 {
        return cpuTimes{}, fmt.Errorf("empty /proc/stat file")
    }

    fields := strings.Fields(lines[0])
    if fields[0] != "cpu" {
        return cpuTimes{}, fmt.Errorf("malformed /proc/stat file")
    }

    var user, nice, system, idle, iowait, irq, softirq, steal, guest, guestnice uint64
    if len(fields) >= 11 {
        fmt.Sscanf(strings.Join(fields[1:], " "), "%d %d %d %d %d %d %d %d %d %d",
            &user, &nice, &system, &idle, &iowait, &irq, &softirq, &steal, &guest, &guestnice)
    } else {
        return cpuTimes{}, fmt.Errorf("insufficient fields in /proc/stat")
    }

    total := user + nice + system + idle + iowait + irq + softirq + steal + guest + guestnice
    return cpuTimes{User: user + nice, System: system, Total: total}, nil
}

// getTotalSystemMemory reads /proc/meminfo to get the total system memory in KB.
func getTotalSystemMemory() (uint64, error) {
    data, err := os.ReadFile("/proc/meminfo")
    if err != nil {
        return 0, err
    }
    lines := strings.Split(string(data), "\n")
    for _, line := range lines {
        if strings.HasPrefix(line, "MemTotal:") {
            fields := strings.Fields(line)
            if len(fields) < 2 {
                return 0, fmt.Errorf("malformed MemTotal line in /proc/meminfo")
            }
            totalMem, err := strconv.ParseUint(fields[1], 10, 64)
            if err != nil {
                return 0, err
            }
            return totalMem, nil // Value is in KB
        }
    }
    return 0, fmt.Errorf("could not find MemTotal in /proc/meminfo")
}

// updateStats runs in a separate goroutine to periodically collect system data.
func updateStats() {
    for {
        // Get the total system memory once per update cycle.
        totalSystemMemKB, err := getTotalSystemMemory()
        if err != nil {
            fmt.Fprintf(os.Stderr, "Error getting total system memory: %v\n", err)
            time.Sleep(1 * time.Second)
            continue
        }
        totalSystemMemBytes := totalSystemMemKB * 1024

        // Get the current total system jiffies.
        currentCPUTimes, err := getJiffies()
        if err != nil {
            fmt.Fprintf(os.Stderr, "Error getting system jiffies: %v\n", err)
            time.Sleep(1 * time.Second)
            continue
        }

        // Calculate the total CPU time difference since the last call.
        totalCPUDelta := float64(currentCPUTimes.Total - lastCPUTimes.Total)

        var processList []ProcessInfo
        var currentProcessCPUTimes = make(map[int32]cpuTimes)

        // Read all process directories from /proc
        procDirs, err := filepath.Glob("/proc/[0-9]*")
        if err != nil {
            fmt.Fprintf(os.Stderr, "Error globbing /proc: %v\n", err)
            time.Sleep(1 * time.Second)
            continue
        }

        for _, dir := range procDirs {
            pid, err := strconv.Atoi(filepath.Base(dir))
            if err != nil {
                continue // Not a process directory
            }

            // Read /proc/[pid]/stat for CPU info
            statFile := filepath.Join(dir, "stat")
            data, err := os.ReadFile(statFile)
            if err != nil {
                continue // Process may have ended
            }
            fields := strings.Fields(string(data))
            if len(fields) < 22 {
                continue // Malformed stat file
            }

            utime, _ := strconv.ParseUint(fields[13], 10, 64)
            stime, _ := strconv.ParseUint(fields[14], 10, 64)

            // This is the CPU usage for a single process.
            processTotalJiffies := utime + stime

            // Save the current jiffies for this process.
            currentProcessCPUTimes[int32(pid)] = cpuTimes{
                User: utime,
                System: stime,
                Total: processTotalJiffies,
            }

            // Calculate the delta and percentage if we have previous data.
            var cpuPercent float64
            if lastProcTimes, ok := lastProcessCPUTimes[int32(pid)]; ok {
                procCPUDelta := float64(processTotalJiffies - lastProcTimes.Total)
                if totalCPUDelta > 0 {
                    cpuPercent = (procCPUDelta / totalCPUDelta) * 100
                }
            }

            // Read /proc/[pid]/statm for memory info
            statmFile := filepath.Join(dir, "statm")
            data, err = os.ReadFile(statmFile)
            if err != nil {
                continue
            }
            memFields := strings.Fields(string(data))
            if len(memFields) < 2 {
                continue
            }
            residentMemPages, _ := strconv.ParseUint(memFields[1], 10, 64)

            // resident memory is in pages, usually 4KB.
            // Calculate memory percentage against total system memory.
            var memPercent float64
            if totalSystemMemBytes > 0 {
                memBytes := residentMemPages * 4096
                memPercent = (float64(memBytes) / float64(totalSystemMemBytes)) * 100
            }

            // Read /proc/[pid]/comm for the process name
            commFile := filepath.Join(dir, "comm")
            nameBytes, err := os.ReadFile(commFile)
            name := "unknown"
            if err == nil {
                name = strings.TrimSpace(string(nameBytes))
            }

            processList = append(processList, ProcessInfo{
                Name: name,
                CPU:  cpuPercent,
                Mem:  memPercent,
            })
        }

        // Sort processes by CPU usage in descending order
        sort.Slice(processList, func(i, j int) bool {
            return processList[i].CPU > processList[j].CPU
        })

        // Update the global state with the new data.
        mutex.Lock()
        latestStats.Store("stats", SystemStats{
            Processes: processList,
        })
        lastCPUTimes = currentCPUTimes
        lastProcessCPUTimes = currentProcessCPUTimes
        mutex.Unlock()

        // Wait for 1 second before collecting the stats again.
        time.Sleep(1 * time.Second)
    }
}

func main() {
    // Start the background goroutine to collect stats.
    go updateStats()

    http.HandleFunc("/api/stats", handleStats)
    http.ListenAndServe(":8081", nil)
}

func handleStats(w http.ResponseWriter, r *http.Request) {
    w.Header().Set("Content-Type", "application/json")

    val, ok := latestStats.Load("stats")
    if !ok {
        http.Error(w, "Stats not ready", http.StatusInternalServerError)
        return
    }

    stats, ok := val.(SystemStats)
    if !ok {
        http.Error(w, "Type assertion failed", http.StatusInternalServerError)
        return
    }

    if err := json.NewEncoder(w).Encode(stats); err != nil {
        http.Error(w, "Failed to encode JSON", http.StatusInternalServerError)
    }
}
