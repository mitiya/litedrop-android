package mobile

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

type reverseSignal struct {
	nostrSignalMsg
	author    string
	id        string
	createdAt int64
}

type reverseJob struct {
	cancel context.CancelFunc
}

type reversePeer struct {
	id        string
	createdAt int64
	requested bool
}

// Reverse signals describe the listening socket on the receiver, even though
// the sender opens the TCP connection. The receiver still sends AUTH and salt.
func acceptReverse(ctx context.Context, signals <-chan reverseSignal, serve func(context.Context, net.Conn) bool, report func(string), offer func(reverseSignal)) {
	type update struct {
		author string
		job    *reverseJob
		status string
		done   bool
	}
	running := make(map[string]*reverseJob)
	latest := make(map[string]reversePeer)
	updates := make(chan update)
	jobs, cancelJobs := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancelJobs()
		workers.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case update := <-updates:
			if running[update.author] != update.job {
				continue
			}
			if update.done {
				delete(running, update.author)
			}
			if update.status != "" {
				report(update.status)
			}
		case signal, open := <-signals:
			if !open {
				return
			}
			if signal.ICE != nil {
				if signal.Phase == "ice_offer" {
					offer(signal)
				}
				continue
			}
			if signal.Phase != "reverse_addrs" && signal.Phase != "switch_relay" && signal.Phase != "direct_ok" {
				continue
			}
			previous, seen := latest[signal.author]
			if seen && (signal.id == previous.id || signal.createdAt < previous.createdAt) {
				continue
			}
			latest[signal.author] = reversePeer{
				id: signal.id, createdAt: signal.createdAt, requested: previous.requested || signal.Phase == "reverse_addrs",
			}
			if job := running[signal.author]; job != nil {
				job.cancel()
				delete(running, signal.author)
			}
			if signal.Phase == "switch_relay" {
				if previous.requested {
					report("relay")
				} else {
					report("relayWithoutRequest")
				}
			}
			if signal.Phase != "reverse_addrs" {
				continue
			}
			addresses := reverseAddresses(signal.Addrs)
			if len(addresses) == 0 {
				report("noAddresses")
				continue
			}
			if len(running) >= 4 {
				continue
			}
			report("trying")
			request, cancel := context.WithCancel(jobs)
			job := &reverseJob{cancel: cancel}
			running[signal.author] = job
			workers.Go(func() {
				defer cancel()
				reached := serveReverseRequest(request, addresses, serve, func() {
					select {
					case updates <- update{author: signal.author, job: job, status: "connected"}:
					case <-request.Done():
					}
				})
				status := ""
				if !reached {
					status = "unreachable"
				}
				select {
				case updates <- update{author: signal.author, job: job, status: status, done: true}:
				case <-jobs.Done():
				}
			})
		}
	}
}

var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

func reverseAddresses(values []string) []string {
	addresses := make([]string, 0, len(values))
	seen := make(map[string]bool)
	for _, value := range values {
		if validAddress(value) && !seen[value] {
			addresses = append(addresses, value)
			seen[value] = true
		}
	}
	slices.SortStableFunc(addresses, func(a, b string) int { return reverseAddressPriority(a) - reverseAddressPriority(b) })
	return addresses[:min(len(addresses), 8)]
}

func reverseAddressPriority(address string) int {
	host, _, _ := net.SplitHostPort(address)
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return 0 // The receiver may advertise a hostname.
	}
	ip = ip.Unmap()
	if ip.IsGlobalUnicast() && !ip.IsPrivate() && !carrierNAT.Contains(ip) {
		return 0
	}
	return 1
}

func serveReverseRequest(ctx context.Context, addresses []string, serve func(context.Context, net.Conn) bool, connected func()) bool {
	probes, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	ready := make(chan string, len(addresses))
	for _, address := range addresses {
		workers.Go(func() {
			if connectReverse(probes, address, serve) {
				ready <- address
			} else {
				ready <- ""
			}
		})
	}
	var address string
	for range addresses {
		if address = <-ready; address != "" {
			break
		}
	}
	cancel()
	workers.Wait()
	if address == "" || ctx.Err() != nil {
		return false
	}
	connected()
	// The desktop closes its probe, then uses up to six persistent connections
	// for ranges. Keep supplying connections for those workers and for HASH.
	for range 6 {
		workers.Go(func() {
			for connectReverse(ctx, address, serve) && waitContext(ctx, 300*time.Millisecond) {
			}
		})
	}
	workers.Wait()
	return true
}

func connectReverse(ctx context.Context, address string, serve func(context.Context, net.Conn) bool) bool {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	for attempt := 0; attempt < 4 && ctx.Err() == nil; attempt++ {
		if attempt > 0 && !waitContext(ctx, time.Duration(attempt)*500*time.Millisecond) {
			return false
		}
		if conn, err := dialer.DialContext(ctx, "tcp", address); err == nil && serve(ctx, conn) {
			return ctx.Err() == nil
		}
	}
	return false
}

func waitContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
