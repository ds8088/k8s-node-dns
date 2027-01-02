package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"codeberg.org/miekg/dns/dnsutil"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(discoveryv1.AddToScheme(scheme))
}

func main() {
	var (
		zone = flag.String("zone", "", "DNS zone FQDN (example: lb.pootis.network). Required.")
		bind = flag.String("bind", "", "DNS listen address (default: all addresses).")
		port = flag.Int("port", 53, "DNS listen port.")

		ttl   = flag.Uint("ttl", 30, "TTL for A/AAAA records, in seconds.")
		soaNS = flag.String("soa-ns", "", "SOA nameservers, semicolon-separated, with optional glue records (separated by commas) and delimited by a colon. "+
			"Example: ns1.lb.pootis.network:1.1.1.1,2001:db8::1;ns2.pootis.network. The first entry is the SOA primary NS. Required.")
		soaEmail       = flag.String("soa-email", "", "SOA admin email (example: admin@pootis.network). Required.")
		soaRefresh     = flag.Uint("soa-refresh", 3600, "SOA refresh interval, in seconds.")
		soaRetry       = flag.Uint("soa-retry", 900, "SOA retry interval, in seconds.")
		soaExpire      = flag.Uint("soa-expire", 86400, "SOA expire interval, in seconds.")
		soaTTL         = flag.Uint("soa-ttl", 30, "SOA TTL, in seconds.")
		soaNegativeTTL = flag.Uint("soa-neg-ttl", 30, "SOA negative TTL, in seconds.")

		areasAnnotation = flag.String("areas-annotation", "k8s.pootis.network/node-areas", "Node annotation key for area membership.")
		ipsAnnotation   = flag.String("ips-annotation", "k8s.pootis.network/node-ips", "Node annotation key for IPs.")

		serviceAnnotation = flag.String("service-annotation", "k8s.pootis.network/dns", "Service annotation key that opts a Service into DNS management.")
	)

	areaAliases := map[string]string{}
	flag.Func("area-alias", "Serve an additional FQDN from an area (example: pootis.network=external). May be repeated.", func(s string) error {
		return addAreaAlias(areaAliases, s)
	})

	serviceAliases := map[string]string{}
	flag.Func("service-alias", "Serve an additional FQDN from an annotated Service (FQDN=namespace/service). May be repeated.", func(s string) error {
		return addServiceAlias(serviceAliases, s)
	})

	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log

	if *zone == "" || *soaNS == "" || *soaEmail == "" {
		fmt.Fprintln(os.Stderr, "--zone, --soa-ns, and --soa-email are required")
		flag.Usage()
		os.Exit(1)
	}

	if !strings.Contains(*soaEmail, "@") {
		fmt.Fprintln(os.Stderr, "--soa-email must contain a \"@\" symbol")
		os.Exit(1)
	}

	if *port <= 0 || *port > 65535 {
		fmt.Fprintln(os.Stderr, "--port must be between 1 and 65535")
		os.Exit(1)
	}

	zoneFQDN := strings.ToLower(toFQDN(*zone))
	soaEmailFQDN := strings.ToLower(toEmail(*soaEmail))

	for name := range areaAliases {
		if dnsutil.IsBelow(zoneFQDN, name) {
			fmt.Fprintf(os.Stderr, "--area-alias: %s must be outside %s\n", name, zoneFQDN)
			os.Exit(1)
		}
	}

	// Handle conflicts with area aliases.
	for name := range serviceAliases {
		_, ok := areaAliases[name]
		if ok || dnsutil.IsBelow(zoneFQDN, name) {
			fmt.Fprintf(os.Stderr, "--service-alias: %s must be outside %s and differ from area aliases\n", name, zoneFQDN)
			os.Exit(1)
		}
	}

	nameservers, err := parseNameservers(*soaNS, zoneFQDN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "--soa-ns: %v\n", err)
		os.Exit(1)
	}

	store := NewStore()

	dnsCfg := DNSConfig{
		Zone:           zoneFQDN,
		AreaAliases:    areaAliases,
		ServiceAliases: serviceAliases,
		BindAddr:       net.JoinHostPort(*bind, strconv.Itoa(*port)),
		TTL:            toUint32Saturate(ttl),
		Nameservers:    nameservers,
		SOA: SOAConfig{
			Email:       soaEmailFQDN,
			TTL:         toUint32Saturate(soaTTL),
			Refresh:     toUint32Saturate(soaRefresh),
			Retry:       toUint32Saturate(soaRetry),
			Expire:      toUint32Saturate(soaExpire),
			NegativeTTL: toUint32Saturate(soaNegativeTTL),
		},
	}

	ctx := ctrl.SetupSignalHandler()
	ready := &atomic.Bool{}

	go func() {
		if dnsErr := StartDNS(ctx, dnsCfg, store, ready.Load); dnsErr != nil {
			log.Error(dnsErr, "DNS server failed")
			os.Exit(1)
		}
	}()

	// This used to support leader election but it's best to elide it
	// because it is not used: we never perform a cluster write,
	// and every replica must always run the reconcilers to keep
	// its own in-memory store populated so it can serve DNS.
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0", // "0" disables the metrics server
		},
	})
	if err != nil {
		log.Error(err, "unable to create manager")
		os.Exit(1)
	}

	nodeReconciler := NewNodeReconciler(mgr.GetClient(), store, *areasAnnotation, *ipsAnnotation)
	if err := nodeReconciler.SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to setup node controller")
		os.Exit(1)
	}

	serviceReconciler := NewServiceReconciler(mgr.GetClient(), store, *serviceAnnotation)
	if err := serviceReconciler.SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to setup service controller")
		os.Exit(1)
	}

	// Flip the readiness gate once the caches have synced.
	if err := mgr.Add(manager.RunnableFunc(func(runCtx context.Context) error {
		if !mgr.GetCache().WaitForCacheSync(runCtx) {
			return errors.New("failed to wait for caches to sync")
		}

		ready.Store(true)
		log.Info("informer caches synced; DNS server is now authoritative")

		<-runCtx.Done()
		return nil
	})); err != nil {
		log.Error(err, "unable to register cache-sync runnable function")
		os.Exit(1)
	}

	log.Info("starting controller", "zone", zoneFQDN)

	if err := mgr.Start(ctx); err != nil {
		log.Error(err, "manager exited with error")
		os.Exit(1)
	}
}

// parseNameservers parses the --soa-ns flag value.
//
// Nameservers should be formatted as such:
//   - one or more semicolon-separated entries of the form "fqdn:glue1,glue2";
//   - each entry consists of a nameserver FQDN and zero, one, or more glue records;
//   - nameserver FQDN is delimited from its glue with a colon;
//   - glue records are delimited by a colon.
//
// zone must be a normalised FQDN (lowercase and with a trailing dot).
func parseNameservers(s, zone string) ([]NSConfig, error) {
	nameservers := []NSConfig{}

	for part := range strings.SplitSeq(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		nsFQDN, glueStr, ok := strings.Cut(part, ":")
		nsFQDN = strings.ToLower(toFQDN(strings.TrimSpace(nsFQDN)))

		glueAddrs := []netip.Addr{}
		if ok {
			for glue := range strings.SplitSeq(glueStr, ",") {
				glue = strings.TrimSpace(glue)
				if glue == "" {
					continue
				}

				addr, err := netip.ParseAddr(glue)
				if err != nil {
					return nil, fmt.Errorf("invalid glue IP %v for nameserver %v: %w", glue, nsFQDN, err)
				}

				glueAddrs = append(glueAddrs, addr)
			}
		}

		nameservers = append(nameservers, NSConfig{FQDN: nsFQDN, Glue: glueAddrs})
	}

	if len(nameservers) == 0 {
		return nil, errors.New("at least one nameserver is expected")
	}

	// All in-zone NS should have glue records.
	for _, ns := range nameservers {
		if dnsutil.IsBelow(zone, ns.FQDN) && len(ns.Glue) == 0 {
			return nil, fmt.Errorf("nameserver %v is in-zone but has no glue records", ns.FQDN)
		}
	}

	return nameservers, nil
}

func addAreaAlias(aliases map[string]string, s string) error {
	name, area, ok := strings.Cut(strings.ToLower(s), "=")
	if !ok || !labelRegexp.MatchString(area) {
		return fmt.Errorf("expected alias to be in \"FQDN=area\" format, got %q", s)
	}

	return addAlias(aliases, name, area)
}

func addServiceAlias(aliases map[string]string, s string) error {
	name, target, ok := strings.Cut(strings.ToLower(s), "=")
	ns, svc, _ := strings.Cut(target, "/")
	if !ok || !labelRegexp.MatchString(ns) || !labelRegexp.MatchString(svc) {
		return fmt.Errorf("expected FQDN=namespace/service, got %q", s)
	}

	return addAlias(aliases, name, target)
}

func addAlias(aliases map[string]string, name, target string) error {
	name = toFQDN(name)
	if len(name) > 254 {
		return fmt.Errorf("alias name %q is too long", name)
	}

	for s := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		if !labelRegexp.MatchString(s) {
			return fmt.Errorf("invalid alias name %q", name)
		}
	}

	if _, ok := aliases[name]; ok {
		return fmt.Errorf("duplicate alias %q", name)
	}

	aliases[name] = target
	return nil
}

func toFQDN(s string) string {
	if !strings.HasSuffix(s, ".") {
		return s + "."
	}

	return s
}

func toEmail(s string) string {
	before, after, found := strings.Cut(s, "@")
	if !found {
		return toFQDN(s)
	}

	return toFQDN(strings.ReplaceAll(before, ".", "\\.") + "." + after)
}

func toUint32Saturate(ptr *uint) uint32 {
	if *ptr > math.MaxUint32 {
		return math.MaxUint32
	}

	return uint32(*ptr)
}
