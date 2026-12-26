package main

import (
	"net"
	"net/http"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"external-dns-openstack-webhook/internal/designate/provider"
	"external-dns-openstack-webhook/internal/metrics"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/provider/webhook/api"
)

const (
	defaultWebhookServerAddr = "127.0.0.1:8888"
	defaultStatusServerAddr  = "0.0.0.0:8080"
)

func main() {
	var domainFilters []string
	var allProjects bool
	var httpClientMetrics bool
	var webhookServerAddr string
	var statusServerAddr string
	pflag.StringArrayVar(&domainFilters, "domain-filter", []string{}, "List of domains to work on (can be specified multiple times)")
	pflag.BoolVar(&allProjects, "all-projects", false, "Manage all zones and recordsets regardless of the project the service user resides in (requires an admin or appropriately scoped token)")
	pflag.BoolVar(&httpClientMetrics, "http-client-metrics", false, "Expose Prometheus metrics (request counts, connection errors, durations and in-flight requests) for the HTTP calls made to OpenStack")
	pflag.StringVar(&webhookServerAddr, "webhook-server-address", defaultWebhookServerAddr, "Address to bind the webhook server to")
	pflag.StringVar(&statusServerAddr, "status-server-address", defaultStatusServerAddr, "Address to bind the status and metrics server to")
	pflag.Parse()

	log.SetLevel(log.DebugLevel)

	startedChan := make(chan struct{})
	httpApiStarted := false

	go func() {
		<-startedChan
		httpApiStarted = true
	}()

	m := http.NewServeMux()
	m.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if !httpApiStarted {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	m.HandleFunc("/metrics", promhttp.Handler().ServeHTTP)

	go func() {
		log.Debugf("Starting status server on %s", statusServerAddr)
		s := &http.Server{
			Addr:    statusServerAddr,
			Handler: m,
		}

		l, err := net.Listen("tcp", statusServerAddr)
		if err != nil {
			log.Fatal(err)
		}
		err = s.Serve(l)
		if err != nil {
			log.Fatalf("status listener stopped : %s", err)
		}
	}()

	epf := endpoint.NewDomainFilter(domainFilters)
	dp, err := provider.NewDesignateProvider(*epf, allProjects, false, httpClientMetrics)
	if err != nil {
		log.Fatalf("NewDesignateProvider: %v", err)
		metrics.OpenstackConnectionMetric.Set(0)
	}
	metrics.OpenstackConnectionMetric.Set(1)
	log.Debugf("Connected to OpenStack API")

	log.Debugf("Starting webhook server on %s", webhookServerAddr)
	api.StartHTTPApi(api.ServerOptions{
		Provider:     dp,
		StartedChan:  startedChan,
		ReadTimeout:  0,
		WriteTimeout: 0,
		ProviderPort: webhookServerAddr,
	},
	)
}
