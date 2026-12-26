// mtlsperf measures raw TCP latency and throughput between two workloads. It
// is run unchanged with workload mTLS off and on, so that the difference is the
// cost of the two proxies on the path.
//
//	mtlsperf -serve :9100
//	mtlsperf -dial perf.mesh:9100 -mode reuse|connect|stream -c 32 -d 15s
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"slices"
	"sync"
	"time"
)

const chunk = 64 << 10

func main() {
	serve := flag.String("serve", "", "listen address")
	dial := flag.String("dial", "", "server address")
	mode := flag.String("mode", "reuse", "reuse: 1 KiB round trips on kept connections; connect: a new connection per round trip; stream: bulk bytes")
	conns := flag.Int("c", 32, "concurrent connections")
	dur := flag.Duration("d", 15*time.Second, "how long to run")
	flag.Parse()
	if *serve != "" {
		server(*serve)
		return
	}
	client(*dial, *mode, *conns, *dur)
}

// A request is its reply size, then that many bytes back; size 0 asks for bulk
// data until the client closes.
func server(addr string) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			defer c.Close()
			buf := make([]byte, chunk)
			for {
				if _, err := io.ReadFull(c, buf[:4]); err != nil {
					return
				}
				n := int(binary.BigEndian.Uint32(buf))
				if n == 0 {
					for {
						if _, err := c.Write(buf); err != nil {
							return
						}
					}
				}
				if _, err := c.Write(buf[:min(n, chunk)]); err != nil {
					return
				}
			}
		}()
	}
}

func client(addr, mode string, conns int, dur time.Duration) {
	var (
		mu       sync.Mutex
		times    []time.Duration
		bytes    int64
		failures int
		wg       sync.WaitGroup
	)
	end := time.Now().Add(dur)
	for range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var c net.Conn
			var mine []time.Duration
			var got int64
			failed := 0
			buf := make([]byte, chunk)
			for time.Now().Before(end) {
				start := time.Now()
				if c == nil {
					var err error
					if c, err = net.DialTimeout("tcp", addr, 5*time.Second); err != nil {
						failed++
						time.Sleep(100 * time.Millisecond)
						continue
					}
					_ = c.SetDeadline(end.Add(5 * time.Second))
				}
				size := 1024
				if mode == "stream" {
					size = 0
				}
				binary.BigEndian.PutUint32(buf, uint32(size))
				_, err := c.Write(buf[:4])
				for err == nil && mode == "stream" && time.Now().Before(end) {
					var n int
					n, err = c.Read(buf)
					got += int64(n)
				}
				if err == nil && mode != "stream" {
					_, err = io.ReadFull(c, buf[:size])
				}
				if err != nil {
					failed++
					c.Close()
					c = nil
					continue
				}
				if mode != "stream" {
					mine = append(mine, time.Since(start))
					got += int64(size)
				}
				if mode != "reuse" {
					c.Close()
					c = nil
				}
			}
			mu.Lock()
			times, bytes, failures = append(times, mine...), bytes+got, failures+failed
			mu.Unlock()
		}()
	}
	wg.Wait()
	fmt.Printf("mode=%s c=%d d=%s failures=%d", mode, conns, dur, failures)
	if mode == "stream" {
		fmt.Printf(" throughput=%.0f MiB/s\n", float64(bytes)/dur.Seconds()/(1<<20))
		return
	}
	if len(times) == 0 {
		fmt.Println(" no completed requests")
		return
	}
	slices.Sort(times)
	at := func(p float64) time.Duration { return times[int(p*float64(len(times)-1))].Round(time.Microsecond) }
	fmt.Printf(" requests/s=%.0f p50=%s p99=%s max=%s\n", float64(len(times))/dur.Seconds(), at(0.5), at(0.99), at(1))
}
