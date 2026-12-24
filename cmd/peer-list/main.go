/*
Copyright 2014 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// A small utility program to lookup hostnames of endpoints in a service.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	pollPeriod = 1 * time.Second
)

var (
	onChange    = flag.String("on-change", "", "Script to run on change, must accept a new line separated list of peers via stdin.")
	onStart     = flag.String("on-start", "", "Script to run on start, must accept a new line separated list of peers via stdin.")
	svc         = flag.String("service", "", "Governing service responsible for the DNS records of the domain this pod is in.")
	namespace   = flag.String("ns", "", "The namespace this pod is running in. If unspecified, the POD_NAMESPACE env var is used.")
	removeAfter = flag.Int("remove-after", 0, "Report a peer as removed only after it has been missing from this many lookups in a row.")
	knownPeers  = flag.String("known-peers", "", "File to keep the known peers in, so -remove-after also covers peers known before a restart.")
	domain      = flag.String("domain", "", "The Cluster Domain which is used by the Cluster, if not set it tries to determine it from /etc/resolv.conf file.")
)

func lookup(ctx context.Context, svcName string) (sets.Set[string], error) {
	endpoints := sets.New[string]()
	_, srvRecords, err := net.DefaultResolver.LookupSRV(ctx, "", "", svcName)
	if err != nil {
		return endpoints, err
	}
	for _, srvRecord := range srvRecords {
		// The SRV records ends in a "." for the root domain
		ep := fmt.Sprintf("%v", srvRecord.Target[:len(srvRecord.Target)-1])
		endpoints.Insert(ep)
	}
	return endpoints, nil
}

// keepMissing adds the known peers missing from found back to it, until they have been
// missing from more than limit lookups in a row. missed holds the count of each peer.
func keepMissing(known, found sets.Set[string], missed map[string]int, limit int) sets.Set[string] {
	for peer := range missed {
		if found.Has(peer) {
			delete(missed, peer)
		}
	}

	peers := found.Clone()
	for peer := range known.Difference(found) {
		missed[peer]++
		if missed[peer] > limit {
			delete(missed, peer)
			continue
		}
		peers.Insert(peer)
	}
	return peers
}

func readKnownPeers(path string) (sets.Set[string], error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return sets.New(strings.Fields(string(data))...), nil
}

func writeKnownPeers(path string, peers sets.Set[string]) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(sets.List(peers), "\n")+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func shellOut(ctx context.Context, sendStdin, script string) {
	log.Printf("execing: %v with stdin: %v", script, sendStdin)
	cmd := exec.CommandContext(ctx, script)
	cmd.Stdin = strings.NewReader(sendStdin + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Fatalf("Failed to execute %v: %v, err: %v", script, string(out), err)
	}
	log.Print(string(out))
}

func main() {
	if pid := os.Getpid(); pid != 1 {
		panic(fmt.Sprintf("pid is %d but should be 1", pid))
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	flag.Parse()

	ns := *namespace
	if ns == "" {
		ns = os.Getenv("POD_NAMESPACE")
	}
	log.Printf("Peer finder enter")
	var domainName string

	// If domain is not provided, try to get it from resolv.conf
	if *domain == "" {
		resolvConfBytes, err := os.ReadFile("/etc/resolv.conf")
		resolvConf := string(resolvConfBytes)
		if err != nil {
			log.Fatal("Unable to read /etc/resolv.conf")
		}

		var re *regexp.Regexp
		if ns == "" {
			// Looking for a domain that looks like with *.svc.**
			re, err = regexp.Compile(`\A(.*\n)*search\s{1,}(.*\s{1,})*(?P<goal>[a-zA-Z0-9-]{1,63}.svc.([a-zA-Z0-9-]{1,63}\.)*[a-zA-Z0-9]{2,63})`)
		} else {
			// Looking for a domain that looks like svc.**
			re, err = regexp.Compile(`\A(.*\n)*search\s{1,}(.*\s{1,})*(?P<goal>svc.([a-zA-Z0-9-]{1,63}\.)*[a-zA-Z0-9]{2,63})`)
		}
		if err != nil {
			log.Fatalf("Failed to create regular expression: %v", err)
		}

		groupNames := re.SubexpNames()
		result := re.FindStringSubmatch(resolvConf)
		for k, v := range result {
			if groupNames[k] == "goal" {
				if ns == "" {
					// Domain is complete if ns is empty
					domainName = v
				} else {
					// Need to convert svc.** into ns.svc.**
					domainName = ns + "." + v
				}
				break
			}
		}
		log.Printf("Determined Domain to be %s", domainName)
	} else {
		domainName = strings.Join([]string{ns, "svc", *domain}, ".")
	}

	if *svc == "" || domainName == "" || (*onChange == "" && *onStart == "") {
		log.Fatalf("Incomplete args, require -on-change and/or -on-start, -service and -ns or an env var for POD_NAMESPACE.")
	}

	script := *onStart
	if script == "" {
		script = *onChange
		log.Printf("No on-start supplied, on-change %v will be applied on start.", script)
	}

	ticker := time.NewTicker(pollPeriod)
	defer ticker.Stop()

	peers := sets.New[string]()
	missed := make(map[string]int)

	// starts with the peers from before a restart; peers stays empty, so the script still runs
	known := sets.New[string]()
	if *knownPeers != "" {
		var err error
		if known, err = readKnownPeers(*knownPeers); err != nil {
			log.Fatalf("Failed to read known peers: %v", err)
		}
	}

	for script != "" {
		select {
		case <-ctx.Done():
			log.Println("Termination signal received")
			script = ""
		case <-ticker.C:
			newPeers, err := lookup(ctx, *svc)
			if err != nil {
				log.Printf("%v", err)

				// a failed lookup doesn't say which peers are gone
				if *removeAfter > 0 {
					continue
				}

				if lerr, ok := err.(*net.DNSError); ok && lerr.IsNotFound {
					// Service not resolved - no endpoints, so reset peers list
					peers = sets.New[string]()
					continue
				}
			}

			newPeers = keepMissing(known, newPeers, missed, *removeAfter)
			if *knownPeers != "" && !newPeers.Equal(known) {
				if err := writeKnownPeers(*knownPeers, newPeers); err != nil {
					log.Printf("Failed to write known peers: %v", err)
				}
			}
			known = newPeers

			if strings.Join(sets.List(peers), ":") != strings.Join(sets.List(newPeers), ":") {
				log.Printf("Peer list updated\nwas %v\nnow %v", sets.List(peers), sets.List(newPeers))

				peerList := sets.List(newPeers)
				sort.Strings(peerList)
				shellOut(ctx, strings.Join(peerList, "\n"), script)
				peers = newPeers
			}
			script = *onChange
		}
	}

	log.Printf("Peer finder exiting")
}
