// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"math"
	"regexp"
	"strconv"
	"strings"

	"gitea.dev/modules/util"
)

var (
	labelPattern   = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$")
	regionPattern  = regexp.MustCompile("^[a-z]{2}(-[a-z0-9]+)+$")
	zoneLetter     = regexp.MustCompile("^-?[a-z]$")
	zoneNumber     = regexp.MustCompile("^-[1-9][0-9]*$")
	resourceID     = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9-]{0,127}$")
	imageID        = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$")
	aliyunType     = regexp.MustCompile("^ecs[.][a-zA-Z0-9-]+[.][a-zA-Z0-9-]+$")
	tencentType    = regexp.MustCompile("^[A-Za-z0-9-]+[.][A-Za-z0-9-]+$")
	diskPattern    = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9_-]{0,63}$")
	imageComponent = regexp.MustCompile("^[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*$")
	imageTag       = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$")
	imageDigest    = regexp.MustCompile("^sha256:[a-f0-9]{64}$")
	registryLabel  = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
)

func ValidateLabel(label string) error {
	if !labelPattern.MatchString(label) || strings.EqualFold(label, "host") {
		return util.NewInvalidArgumentErrorf("use an alphanumeric runner label with optional dots, dashes or underscores, excluding host")
	}
	return nil
}

// ValidateJobImage accepts only an image reference. The registration service
// adds docker:// itself, so an operator cannot opt into the host executor.
func ValidateJobImage(image string) error {
	bad := util.NewInvalidArgumentErrorf("specify a Docker image reference without a scheme or arguments")
	if image == "" || strings.EqualFold(image, "host") || len(image) > 512 {
		return bad
	}
	name, digest, pinned := strings.Cut(image, "@")
	if pinned && !imageDigest.MatchString(digest) {
		return bad
	}
	if colon := strings.LastIndexByte(name, ':'); colon > strings.LastIndexByte(name, '/') {
		if !imageTag.MatchString(name[colon+1:]) {
			return bad
		}
		name = name[:colon]
	}
	if len(name) > 255 {
		return bad
	}
	parts := strings.Split(name, "/")
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		host, port, hasPort := strings.Cut(parts[0], ":")
		if hasPort {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				return bad
			}
		}
		for component := range strings.SplitSeq(host, ".") {
			if !registryLabel.MatchString(component) {
				return bad
			}
		}
		parts = parts[1:]
	}
	for _, component := range parts {
		if !imageComponent.MatchString(component) {
			return bad
		}
	}
	return nil
}

func validResourceID(id, prefix string) bool {
	value, found := strings.CutPrefix(id, prefix)
	return found && resourceID.MatchString(value)
}

// ValidatePool checks syntax locally. Provider-side availability of a zone,
// image and machine combination is determined by the provider at launch.
func ValidatePool(pool *Pool, provider string) error {
	if pool == nil || pool.ID < 0 || pool.AccountID <= 0 || !validName(strings.TrimSpace(pool.Name)) {
		return util.NewInvalidArgumentErrorf("invalid cloud pool or missing account")
	}
	if err := ValidateLabel(pool.Label); err != nil {
		return err
	}
	if pool.BillingGroup != "" {
		if err := ValidateLabel(pool.BillingGroup); err != nil {
			return err
		}
	}
	if err := ValidateJobImage(pool.JobImage); err != nil {
		return err
	}
	if len(pool.Region) > 63 || !regionPattern.MatchString(pool.Region) || len(pool.Zone) > 80 || !strings.HasPrefix(pool.Zone, pool.Region) {
		return util.NewInvalidArgumentErrorf("invalid cloud region or availability zone")
	}
	if !validResourceID(pool.VPC, "vpc-") || !validResourceID(pool.SecurityGroup, "sg-") {
		return util.NewInvalidArgumentErrorf("invalid VPC or security group")
	}
	if len(pool.InstanceType) > 128 || !diskPattern.MatchString(pool.DiskType) {
		return util.NewInvalidArgumentErrorf("invalid instance or system disk type")
	}
	zoneSuffix := strings.TrimPrefix(pool.Zone, pool.Region)
	switch provider {
	case "aliyun":
		if !zoneLetter.MatchString(zoneSuffix) || !validResourceID(pool.Subnet, "vsw-") || !imageID.MatchString(pool.Image) || !aliyunType.MatchString(pool.InstanceType) {
			return util.NewInvalidArgumentErrorf("invalid ECS zone, vSwitch, image or instance type")
		}
		if pool.BandwidthMbps > 100 {
			return util.NewInvalidArgumentErrorf("ECS bandwidth exceeds 100 Mbps")
		}
	case "tencent":
		if !zoneNumber.MatchString(zoneSuffix) || !validResourceID(pool.Subnet, "subnet-") || !validResourceID(pool.Image, "img-") || !tencentType.MatchString(pool.InstanceType) {
			return util.NewInvalidArgumentErrorf("invalid CVM zone, subnet, image or instance type")
		}
	default:
		return util.NewInvalidArgumentErrorf("unsupported cloud provider")
	}
	if pool.MaxConcurrent < 1 || pool.MaxConcurrent > math.MaxInt32 || pool.DiskGiB < 0 || pool.DiskGiB > math.MaxInt32 || pool.BandwidthMbps < 0 || pool.BandwidthMbps > math.MaxInt32 {
		return util.NewInvalidArgumentErrorf("invalid concurrency, disk size or bandwidth")
	}
	if pool.MonthlyBudgetMicros < 0 || pool.EgressCostMicros < 0 || pool.Currency != "CNY" {
		return util.NewInvalidArgumentErrorf("use a nonnegative monthly budget and outbound traffic price in CNY")
	}
	// The configuration and pricing forms are separate. An unpriced draft can
	// be saved, but can never be enabled or admitted.
	if !pool.Enabled && pool.PriceMode == "site" && pool.HourlyMicros == 0 && pool.LongHourlyMicros == 0 && pool.BaseMicros == 0 && pool.MarkupBPS == 0 && pool.FixedMilli == 0 && pool.AlignedMicros == 0 {
		return nil
	}
	return ValidatePricing(pool)
}
