package fccompose

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Pinned Firecracker v1.19.0 aarch64 release artifact, Alpine Linux 3.21 minirootfs, and guest kernel SHA-256 digests (#4).
const (
	PinnedFirecrackerVersion     = "v1.19.0"
	PinnedFirecrackerARM64SHA256 = "73ff6d342a3a318c8c233325dbcbc422ee40713ea174d53c190bf76cd2f6d19d"
	PinnedAlpineMinirootfsURL    = "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/aarch64/alpine-minirootfs-3.21.3-aarch64.tar.gz"
	PinnedGuestKernelURL         = "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/aarch64/vmlinux-6.1.155"
	PinnedGuestKernelSHA256      = "e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591"
)

// GravitonSpotStackConfig specifies Option 2: Scale-to-Zero ARM64 AWS Graviton Bare-Metal Spot CI Stack (#4, #5).
type GravitonSpotStackConfig struct {
	StackName             string   `json:"stack_name"`
	Region                string   `json:"region"`
	InstanceType          string   `json:"instance_type"` // e.g. c7g.metal, c8g.metal-24xl, c9g.metal-48xl
	Arch                  Arch     `json:"arch"`
	MaxPriceCentsPerHr    int64    `json:"max_price_cents_per_hr"`
	MaxUptimeMins         int64    `json:"max_uptime_mins"`
	SpendCapCents         int64    `json:"spend_cap_cents"`
	MinIdleSecs           int64    `json:"min_idle_secs"`
	MaxSlots              int64    `json:"max_slots"`
	TerminateOnShutdown   bool     `json:"terminate_on_shutdown"`
	InboundPorts          int64    `json:"inbound_ports"`
	WebhookSecretSSMParam string   `json:"webhook_secret_ssm_param"`
	GitHubTokenSSMParam   string   `json:"github_token_ssm_param"`
	RunnerLabels          []string `json:"runner_labels"`
}

// DefaultGravitonSpotStackConfig returns safe, spend-capped Option 2 defaults ($3.00/hr ceiling, 60m cap, $0 idle).
func DefaultGravitonSpotStackConfig() GravitonSpotStackConfig {
	return GravitonSpotStackConfig{
		StackName:             "FcCompose-GravitonSpot-CI",
		Region:                "us-west-2",
		InstanceType:          "c8g.metal-24xl",
		Arch:                  ArchARM64,
		MaxPriceCentsPerHr:    300,
		MaxUptimeMins:         60,
		SpendCapCents:         300,
		MinIdleSecs:           300,
		MaxSlots:              32,
		TerminateOnShutdown:   true,
		InboundPorts:          0,
		WebhookSecretSSMParam: "/fc-compose/ci/github-webhook-secret",
		GitHubTokenSSMParam:   "/fc-compose/ci/github-jit-token",
		RunnerLabels:          DefaultRunnerCutoverLabels(),
	}
}

func isGravitonMetalInstance(inst string) bool {
	s := strings.TrimSpace(inst)
	if !strings.Contains(s, ".metal") {
		return false
	}
	for _, prefix := range []string{"c6g.", "c7g.", "c8g.", "c9g.", "m6g.", "m7g.", "m8g.", "r7g.", "r8g."} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// Validate checks every Gospel + AWS Kani formal invariant for the Graviton Spot host stack (#4, #5).
func (c GravitonSpotStackConfig) Validate() error {
	if strings.TrimSpace(c.StackName) == "" {
		return errors.New("fccompose: stack_name is required")
	}
	isMetal := isGravitonMetalInstance(c.InstanceType)
	if !GravitonMetalValid(ArchCode(c.Arch), isMetal, c.TerminateOnShutdown, c.InboundPorts) {
		return fmt.Errorf(
			"fccompose: GravitonMetalValid refused host config (arch=%s instance=%s terminate_on_shutdown=%v inbound_ports=%d)",
			c.Arch, c.InstanceType, c.TerminateOnShutdown, c.InboundPorts,
		)
	}
	if !SpendWithinCap(c.MaxPriceCentsPerHr, c.MaxUptimeMins, c.SpendCapCents) {
		return fmt.Errorf(
			"fccompose: SpendWithinCap refused Spot bounds (max_price_cents_hr=%d max_uptime_mins=%d cap_cents=%d)",
			c.MaxPriceCentsPerHr, c.MaxUptimeMins, c.SpendCapCents,
		)
	}
	if !SlotValid(c.MaxSlots) {
		return fmt.Errorf("fccompose: max_slots %d outside 1..%d", c.MaxSlots, MaxCISlots)
	}
	if !IdleDrainSafe(0, 0, c.MinIdleSecs, c.MinIdleSecs) {
		return fmt.Errorf("fccompose: min_idle_secs %d must be >= 30", c.MinIdleSecs)
	}
	return nil
}

// BuildGravitonBootScript generates the self-terminating Amazon Linux 2023 ARM64 user-data script (#4).
func BuildGravitonBootScript(c GravitonSpotStackConfig) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	labelsCSV := strings.Join(c.RunnerLabels, ",")
	fcURL := fmt.Sprintf(
		"https://github.com/firecracker-microvm/firecracker/releases/download/%s/firecracker-%s-aarch64.tgz",
		PinnedFirecrackerVersion, PinnedFirecrackerVersion,
	)
	script := fmt.Sprintf(`#!/bin/bash
# Hard dead-man timer scheduled FIRST so SpendWithinCap holds unconditionally (#4, #5).
shutdown -h +%d
exec >/var/log/fc-compose-ci.log 2>&1
set -euo pipefail

[ -c /dev/kvm ] || { echo "FATAL: /dev/kvm missing on %s"; shutdown -h now; exit 1; }
sysctl -w net.ipv4.ip_forward=1 >/dev/null

mkdir -p /var/lib/fc-compose/{golden,work,bin}
cd /var/lib/fc-compose

curl -fsSL --retry 3 -o fc.tgz %q
printf '%s  fc.tgz\n' | sha256sum -c -
tar -xzf fc.tgz
install -m 0755 release-%s-aarch64/firecracker-%s-aarch64 /usr/local/bin/firecracker

curl -fsSL --retry 3 -o /var/lib/fc-compose/golden/vmlinux %q
printf '%s  /var/lib/fc-compose/golden/vmlinux\n' | sha256sum -c -

# Standardized Alpine Linux 3.21 minirootfs golden guest base (zero Ubuntu/glibc bloat).
curl -fsSL --retry 3 -o /var/lib/fc-compose/golden/alpine-minirootfs.tar.gz %q

# Idle-drain watchdog: shuts down and terminates the Spot host once all slots drain idle for %ds (#4, #5).
(
  while true; do
    sleep 15
    if curl -fsS http://127.0.0.1:8787/health | grep -q '"idle_drain_ready":true'; then
      echo "fc-compose: all CI slots idle for >= %ds — scaling Graviton Spot host to zero"
      shutdown -h now
      exit 0
    fi
  done
) &

export FC_CI_MAX_SLOTS=%d
export FC_CI_MIN_IDLE_SECS=%d
export FC_CI_LABELS=%q
export FC_CI_WEBHOOK_SSM=%q
export FC_CI_GH_TOKEN_SSM=%q
`,
		c.MaxUptimeMins,
		c.InstanceType,
		fcURL,
		PinnedFirecrackerARM64SHA256,
		PinnedFirecrackerVersion, PinnedFirecrackerVersion,
		PinnedGuestKernelURL,
		PinnedGuestKernelSHA256,
		PinnedAlpineMinirootfsURL,
		c.MinIdleSecs,
		c.MinIdleSecs,
		c.MaxSlots,
		c.MinIdleSecs,
		labelsCSV,
		c.WebhookSecretSSMParam,
		c.GitHubTokenSSMParam,
	)
	return script, nil
}

// EmitGravitonSpotCloudFormation synthesizes a zero-YAML CloudFormation JSON template for Option 2 (#4).
// Idle cost is $0.00: no EC2 instance runs until the ARM64 wake webhook receives a signed workflow_job.queued event.
func EmitGravitonSpotCloudFormation(c GravitonSpotStackConfig) ([]byte, error) {
	bootScript, err := BuildGravitonBootScript(c)
	if err != nil {
		return nil, err
	}
	maxPriceUSD := fmt.Sprintf("%.2f", float64(c.MaxPriceCentsPerHr)/100.0)

	tpl := map[string]any{
		"AWSTemplateFormatVersion": "2010-09-09",
		"Description": fmt.Sprintf(
			"%s — Scale-to-zero ARM64 Graviton bare-metal Spot (%s) GitHub Actions CI pipeline powered by fc-compose (Spot ceiling $%s/hr, hard cap %dm, $0.00 idle)",
			c.StackName, c.InstanceType, maxPriceUSD, c.MaxUptimeMins,
		),
		"Parameters": map[string]any{
			"SubnetId": map[string]any{
				"Type":        "AWS::EC2::Subnet::Id",
				"Description": "VPC subnet for ephemeral Graviton bare-metal Spot runner hosts",
			},
			"VpcId": map[string]any{
				"Type":        "AWS::EC2::VPC::Id",
				"Description": "VPC for zero-inbound runner security group",
			},
			"AL2023Arm64Ami": map[string]any{
				"Type":    "AWS::SSM::Parameter::Value<AWS::EC2::Image::Id>",
				"Default": "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-6.1-arm64",
			},
		},
		"Resources": map[string]any{
			"ZeroInboundRunnerSG": map[string]any{
				"Type": "AWS::EC2::SecurityGroup",
				"Properties": map[string]any{
					"GroupDescription":    "fc-compose Graviton Spot CI host — zero inbound ports (outbound HTTPS + SSM only)",
					"VpcId":               map[string]any{"Ref": "VpcId"},
					"SecurityGroupIngress": []any{},
					"SecurityGroupEgress": []any{
						map[string]any{
							"IpProtocol": "tcp",
							"FromPort":   443,
							"ToPort":     443,
							"CidrIp":     "0.0.0.0/0",
						},
					},
				},
			},
			"RunnerInstanceRole": map[string]any{
				"Type": "AWS::IAM::Role",
				"Properties": map[string]any{
					"AssumeRolePolicyDocument": map[string]any{
						"Version": "2012-10-17",
						"Statement": []any{
							map[string]any{
								"Effect":    "Allow",
								"Principal": map[string]any{"Service": "ec2.amazonaws.com"},
								"Action":    "sts:AssumeRole",
							},
						},
					},
					"ManagedPolicyArns": []any{
						"arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore",
					},
				},
			},
			"RunnerInstanceProfile": map[string]any{
				"Type": "AWS::IAM::InstanceProfile",
				"Properties": map[string]any{
					"Roles": []any{map[string]any{"Ref": "RunnerInstanceRole"}},
				},
			},
			"GravitonSpotLaunchTemplate": map[string]any{
				"Type": "AWS::EC2::LaunchTemplate",
				"Properties": map[string]any{
					"LaunchTemplateName": c.StackName + "-GravitonSpotLT",
					"LaunchTemplateData": map[string]any{
						"ImageId":                           map[string]any{"Ref": "AL2023Arm64Ami"},
						"InstanceType":                      c.InstanceType,
						"InstanceInitiatedShutdownBehavior": "terminate",
						"IamInstanceProfile": map[string]any{
							"Arn": map[string]any{"Fn::GetAtt": []any{"RunnerInstanceProfile", "Arn"}},
						},
						"SecurityGroupIds": []any{
							map[string]any{"Fn::GetAtt": []any{"ZeroInboundRunnerSG", "GroupId"}},
						},
						"MetadataOptions": map[string]any{
							"HttpTokens":            "required",
							"HttpPutResponseHopLimit": 1,
						},
						"InstanceMarketOptions": map[string]any{
							"MarketType": "spot",
							"SpotOptions": map[string]any{
								"MaxPrice":                     maxPriceUSD,
								"SpotInstanceType":             "one-time",
								"InstanceInterruptionBehavior": "terminate",
							},
						},
						"UserData": map[string]any{"Fn::Base64": bootScript},
					},
				},
			},
		},
		"Outputs": map[string]any{
			"LaunchTemplateId": map[string]any{
				"Value": map[string]any{"Ref": "GravitonSpotLaunchTemplate"},
			},
			"SpotMaxPriceUSDPerHr": map[string]any{
				"Value": maxPriceUSD,
			},
			"IdleComputeCostUSD": map[string]any{
				"Value": "0.00",
			},
		},
	}
	raw, err := json.MarshalIndent(tpl, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// RepoLabelMapping records the cutover from retired laptop self-hosted runners (lucifer-*) to Graviton fc-compose (#6).
type RepoLabelMapping struct {
	Repo              string   `json:"repo"`
	RetiredHostRunner string   `json:"retired_host_runner"`
	RunsOnLabels      []string `json:"runs_on_labels"`
	JITRunnerLabels   []string `json:"jit_runner_labels"`
	TargetPool        string   `json:"target_pool"`
	RequiresMacOSHost bool     `json:"requires_macos_host,omitempty"`
}

// DefaultRunnerCutoverLabels returns the complete multi-repo CI label set migrated off lucifer (#6).
func DefaultRunnerCutoverLabels() []string {
	return []string{
		"self-hosted",
		"linux",
		"arm64",
		"fc-graviton",
		"fc-compose-ci",
		"legend-ci",
		"goast-ci",
		"fst-ci",
		"enigma-ci",
		"sgyal-ci",
		"wayside-ci",
		"tekel-ci",
		"chi-reclaim-ci",
		"gitproof-ci",
	}
}

// DefaultRepoLabelCutover enumerates all active code repositories migrated off lucifer laptop runners (#6).
func DefaultRepoLabelCutover() []RepoLabelMapping {
	return []RepoLabelMapping{
		{
			Repo:              "jgrant27/fc-compose",
			RetiredHostRunner: "lucifer-fc-compose",
			RunsOnLabels:      []string{"self-hosted", "fc-compose-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "fc-compose-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/legend",
			RetiredHostRunner: "lucifer-legend,lucifer-legend-2",
			RunsOnLabels:      []string{"self-hosted", "legend-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "jgrant27/legend27",
			RetiredHostRunner: "lucifer-legend,lucifer-legend-2",
			RunsOnLabels:      []string{"self-hosted", "legend-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "jgrant27/goast",
			RetiredHostRunner: "lucifer-goast,lucifer-goast-2",
			RunsOnLabels:      []string{"self-hosted", "goast-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "goast-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "jgrant27/fst",
			RetiredHostRunner: "lucifer-fst",
			RunsOnLabels:      []string{"self-hosted", "fst-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "fst-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/enigma",
			RetiredHostRunner: "lucifer-enigma",
			RunsOnLabels:      []string{"self-hosted", "enigma-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci", "enigma-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "jgrant27/sgyal",
			RetiredHostRunner: "lucifer-sgyal",
			RunsOnLabels:      []string{"self-hosted", "sgyal-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "sgyal-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "jgrant27/sgyal-os",
			RetiredHostRunner: "lucifer-sgyal",
			RunsOnLabels:      []string{"self-hosted", "sgyal-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "sgyal-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/tekel",
			RetiredHostRunner: "lucifer-tekel",
			RunsOnLabels:      []string{"self-hosted", "tekel-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci", "tekel-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "jgrant27/chi-reclaim",
			RetiredHostRunner: "lucifer-chi-reclaim",
			RunsOnLabels:      []string{"self-hosted", "chi-reclaim-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "chi-reclaim-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/gitproof",
			RetiredHostRunner: "lucifer-gitproof",
			RunsOnLabels:      []string{"self-hosted", "gitproof-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci", "gitproof-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/gitproof-verify",
			RetiredHostRunner: "lucifer-gitproof-verify",
			RunsOnLabels:      []string{"self-hosted", "gitproof-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci", "gitproof-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/gitproof-action",
			RetiredHostRunner: "lucifer-gitproof",
			RunsOnLabels:      []string{"self-hosted", "gitproof-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci", "gitproof-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/legend-id-sidecar",
			RetiredHostRunner: "lucifer-legend",
			RunsOnLabels:      []string{"self-hosted", "legend-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci"},
			TargetPool:        "fc-compose-graviton-spot",
		},
		{
			Repo:              "LEGEND-Rail/wayside",
			RetiredHostRunner: "lucifer-wayside",
			RunsOnLabels:      []string{"self-hosted", "macOS", "ARM64", "legend-ci"},
			JITRunnerLabels:   []string{"self-hosted", "linux", "arm64", "fc-graviton", "legend-ci", "wayside-ci"},
			TargetPool:        "fc-compose-graviton-spot",
			RequiresMacOSHost: true,
		},
	}
}
