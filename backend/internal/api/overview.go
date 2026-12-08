package api

import (
	"runtime/debug"
	"time"

	"github.com/aidockerfarm/gateway/internal/certificate"
	"github.com/aidockerfarm/gateway/internal/model"
)

var buildVersion, buildCommit string // Set by the image build; native builds can use Go's VCS stamp.

type buildIdentity struct {
	Version string `json:"buildVersion"`
	Commit  string `json:"buildCommit"`
}

func currentBuild() buildIdentity {
	b := buildIdentity{Version: buildVersion, Commit: buildCommit}
	if info, ok := debug.ReadBuildInfo(); ok {
		if b.Version == "" {
			b.Version = info.Main.Version
		}
		if b.Commit == "" {
			for _, setting := range info.Settings {
				if setting.Key == "vcs.revision" {
					b.Commit = setting.Value
					break
				}
			}
		}
	}
	return b
}

type certificateAlert struct {
	Subjects []string  `json:"subjects"`
	State    string    `json:"state"`
	NotAfter time.Time `json:"notAfter"`
}

type certificateSample struct {
	ScannedAt *time.Time          `json:"certificateScannedAt,omitempty"`
	Alerts    *[]certificateAlert `json:"certificateAlerts,omitempty"`
}

// Inventory is sampled on the Certificates page. Only unambiguous managed
// material can raise an overview alert; coverage is not proof of serving.
func (s *Server) cacheCertificateSample(snapshot certificate.Snapshot, err error, managed []string, epoch uint64) {
	sample := certificateSample{}
	if !snapshot.ScannedAt.IsZero() {
		sample.ScannedAt = &snapshot.ScannedAt
	}
	if err == nil && snapshot.PolicyKnown && len(snapshot.Warnings) == 0 {
		alerts := []certificateAlert{}
		selected := make(map[int]bool)
		complete := true
		for _, subject := range managed {
			index, matches := 0, 0
			for i, cert := range snapshot.Certificates {
				if cert.Usage != "managed" {
					continue
				}
				for _, name := range cert.Subjects {
					if certificate.Covers(name, subject) {
						index = i
						matches++
						break
					}
				}
			}
			if matches != 1 {
				complete = false
				continue
			}
			selected[index] = true
		}
		for i, cert := range snapshot.Certificates {
			if selected[i] && cert.State != "valid" {
				alerts = append(alerts, certificateAlert{cert.Subjects, cert.State, cert.NotAfter})
			}
		}
		if complete || len(alerts) > 0 {
			sample.Alerts = &alerts
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != s.certSampleEpoch || (sample.ScannedAt != nil && s.certSample.ScannedAt != nil && sample.ScannedAt.Before(*s.certSample.ScannedAt)) {
		return
	}
	s.certSample = sample
}

func (s *Server) invalidateCertificateSampleLocked() {
	s.certSampleEpoch++
	s.certSample = certificateSample{}
}

type runtimeOverview struct {
	buildIdentity
	model.RuntimeConfirmation
	certificateSample
	Ready       *bool  `json:"ready"`
	ImageDigest string `json:"imageDigest,omitempty"`
}

func (s *Server) runtimeOverview() runtimeOverview {
	s.mu.RLock()
	out := runtimeOverview{buildIdentity: s.build, certificateSample: s.certSample, ImageDigest: s.cfg.ImageDigest}
	s.mu.RUnlock()
	if source, ok := s.reconciler.(interface {
		RuntimeConfirmation() model.RuntimeConfirmation
	}); ok {
		out.RuntimeConfirmation = source.RuntimeConfirmation()
	}
	if s.runtime != nil {
		ready := s.runtime.Ready()
		out.Ready = &ready
	}
	return out
}
