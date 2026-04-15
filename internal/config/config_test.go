package config_test

import (
	"os"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/dathan/go-bmc-proxy-cache/internal/config"
)

func TestConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Config Suite")
}

var _ = Describe("Load", func() {
	BeforeEach(func() {
		Expect(os.Chdir("../..")).To(Succeed())
	})
	AfterEach(func() {
		Expect(os.Chdir("internal/config")).To(Succeed())
	})

	It("loads defaults when conf/config.yaml is absent or minimal", func() {
		cfg, err := config.Load()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Server.Port).To(Equal(8080))
		Expect(cfg.Cache.MaxEntries).To(Equal(50000))
		Expect(cfg.Proxy.TLSSkipVerify).To(BeTrue())
	})

	It("env var SERVER_HOST overrides default", func() {
		Expect(os.Setenv("SERVER_HOST", "10.0.0.1")).To(Succeed())
		defer os.Unsetenv("SERVER_HOST")

		cfg, err := config.Load()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Server.Host).To(Equal("10.0.0.1"))
	})

	It("AUTH_TOKENS env var populates token list", func() {
		Expect(os.Setenv("AUTH_TOKENS", "tok-a,tok-b")).To(Succeed())
		defer os.Unsetenv("AUTH_TOKENS")

		cfg, err := config.Load()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Auth.Tokens).To(ConsistOf("tok-a", "tok-b"))
	})
})
