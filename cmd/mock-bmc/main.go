// mock-bmc is a development-only TLS Redfish emulator for go-bmc-proxy-cache.
// It generates a self-signed certificate on startup and serves a minimal
// Redfish API at https://127.0.0.1:<port>.
//
// Usage:
//
//	./bin/mock-bmc --port 8443
//
// The server prints the X-BMC-Host value to pass to the proxy.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var powerOn = true // current simulated power state

func main() {
	port := flag.String("port", "8443", "TLS port to listen on")
	flag.Parse()

	tlsCfg, err := selfSignedTLS()
	if err != nil {
		slog.Error("generating TLS cert", "err", err)
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/redfish/v1/", handleRoot)
	mux.HandleFunc("/redfish/v1/Systems", handleSystems)
	mux.HandleFunc("/redfish/v1/Systems/1/Processors", handleProcessors)
	mux.HandleFunc("/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", handleReset)

	srv := &http.Server{
		Addr:         "127.0.0.1:" + *port,
		Handler:      mux,
		TLSConfig:    tlsCfg,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	host := "127.0.0.1:" + *port
	slog.Info("mock BMC listening", "addr", "https://"+host)
	slog.Info("proxy header", "X-BMC-Host", host)

	go func() {
		if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			slog.Error("ListenAndServeTLS", "err", err)
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	slog.Info("mock BMC stopped")
}

func handleRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"@odata.id":      "/redfish/v1/",
		"@odata.type":    "#ServiceRoot.v1_8_0.ServiceRoot",
		"Id":             "RootService",
		"Name":           "Root Service",
		"RedfishVersion": "1.8.0",
		"Systems":        map[string]string{"@odata.id": "/redfish/v1/Systems"},
		"Chassis":        map[string]string{"@odata.id": "/redfish/v1/Chassis"},
		"Managers":       map[string]string{"@odata.id": "/redfish/v1/Managers"},
	})
}

func handleSystems(w http.ResponseWriter, _ *http.Request) {
	state := "Off"
	if powerOn {
		state = "On"
	}
	writeJSON(w, map[string]any{
		"@odata.id":            "/redfish/v1/Systems",
		"@odata.type":          "#ComputerSystemCollection.ComputerSystemCollection",
		"Name":                 "Computer System Collection",
		"Members@odata.count":  1,
		"Members":              []map[string]string{{"@odata.id": "/redfish/v1/Systems/1"}},
		"System": map[string]any{
			"@odata.id":   "/redfish/v1/Systems/1",
			"@odata.type": "#ComputerSystem.v1_13_0.ComputerSystem",
			"Id":          "1",
			"Name":        "System",
			"PowerState":  state,
			"Status":      map[string]string{"State": "Enabled", "Health": "OK"},
			"ProcessorSummary": map[string]any{
				"Count":  2,
				"Status": map[string]string{"Health": "OK"},
			},
			"Actions": map[string]any{
				"#ComputerSystem.Reset": map[string]string{
					"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset",
				},
			},
		},
	})
}

func handleProcessors(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"@odata.id":           "/redfish/v1/Systems/1/Processors",
		"@odata.type":         "#ProcessorCollection.ProcessorCollection",
		"Name":                "Processors Collection",
		"Members@odata.count": 2,
		"Members": []map[string]string{
			{"@odata.id": "/redfish/v1/Systems/1/Processors/CPU0"},
			{"@odata.id": "/redfish/v1/Systems/1/Processors/CPU1"},
		},
	})
}

func handleReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	powerOn = false
	slog.Info("ComputerSystem.Reset received — PowerState set to Off")
	writeJSON(w, map[string]any{
		"@Message.ExtendedInfo": []map[string]string{
			{
				"MessageId":  "Base.1.0.Success",
				"Message":    "Successfully Completed Request",
				"Severity":   "OK",
				"Resolution": "None",
			},
		},
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// selfSignedTLS generates an in-memory ECDSA self-signed certificate valid for 24 h.
func selfSignedTLS() (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mock-bmc"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}
