//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const (
	httpPort = 8080
	udpPort  = 8081

	open    traffic = "open"
	blocked traffic = "blocked"
)

type traffic string

var errUnexpectedTraffic = errors.New("unexpected traffic")

type connection struct {
	from     *corev1.Pod
	protocol string
	address  string
}

func (c connection) String() string {
	return fmt.Sprintf("%s/%s -> %s/%s", c.from.Namespace, c.from.Name, c.protocol, c.address)
}

func connections(t *testing.T, cfg *envconf.Config, source, target *appsv1.Deployment) []connection {
	t.Helper()

	addresses := make([]connection, 0, 1+2*replicas)
	addresses = append(addresses, connection{
		protocol: "tcp", address: address(target.Name+"."+target.Namespace, httpPort),
	})

	for _, pod := range readyPods(t, cfg, target.Namespace, target.Name) {
		addresses = append(addresses,
			connection{protocol: "tcp", address: address(pod.Status.PodIP, httpPort)},
			connection{protocol: "udp", address: address(pod.Status.PodIP, udpPort)})
	}

	pods := readyPods(t, cfg, source.Namespace, source.Name)
	all := make([]connection, 0, len(pods)*len(addresses))

	for _, pod := range pods {
		for _, to := range addresses {
			all = append(all, connection{&pod, to.protocol, to.address})
		}
	}

	return all
}

func address(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func wantTraffic(t *testing.T, cfg *envconf.Config, want traffic, source, target *appsv1.Deployment) {
	t.Helper()
	wantConnections(t, cfg, want, connections(t, cfg, source, target)...)
}

// Policies take a moment to reach every node, so this waits for the wanted result.
func wantConnections(t *testing.T, cfg *envconf.Config, want traffic, all ...connection) {
	t.Helper()

	var problems error

	err := poll(t, func(ctx context.Context) (bool, error) {
		latest := tryAll(ctx, cfg, want, all)
		// An attempt cut off by the time limit says nothing about the traffic.
		if ctx.Err() == nil {
			problems = latest
		}

		return latest == nil, nil
	})
	if err != nil {
		t.Fatalf("%v:\n%v", err, problems)
	}
}

func tryAll(ctx context.Context, cfg *envconf.Config, want traffic, all []connection) error {
	var group sync.WaitGroup

	client := cfg.Client().Resources()
	problems := make([]error, len(all))

	for i, conn := range all {
		group.Go(func() {
			problems[i] = try(ctx, client, want, conn)
		})
	}

	group.Wait()

	return errors.Join(problems...)
}

func try(ctx context.Context, client *resources.Resources, want traffic, conn connection) error {
	got, err := observe(ctx, client, conn)
	if err != nil {
		return fmt.Errorf("%s: %w", conn, err)
	}

	if got != want {
		return fmt.Errorf("%s is %s: %w", conn, got, errUnexpectedTraffic)
	}

	return nil
}

// Only a timeout counts as blocked. Any other error means that the check itself did not work.
func observe(ctx context.Context, client *resources.Resources, conn connection) (traffic, error) {
	var stdout, stderr bytes.Buffer

	command := []string{"/agnhost", "connect", "--timeout=2s", "--protocol=" + conn.protocol, conn.address}

	err := client.ExecInPod(ctx, conn.from.Namespace, conn.from.Name, appLabel, command, &stdout, &stderr)
	if err == nil {
		return open, nil
	}

	if strings.HasPrefix(stderr.String(), "TIMEOUT") {
		return blocked, nil
	}

	return "", fmt.Errorf("%w: %s", err, stderr.String())
}
