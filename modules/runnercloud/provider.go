// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package runnercloud contains provider adapters for ephemeral hosted runners.
package runnercloud

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	Aliyun  = "aliyun"
	Tencent = "tencent"
)

var ErrUnsupported = errors.New("cloud runner operation unsupported")

// Credentials never enter the instance payload or public view models.
type Credentials struct {
	AccessKey string
	SecretKey string
}

type Spec struct {
	Region, Zone, Image, InstanceType string
	VPC, Subnet, SecurityGroup        string
	DiskType                          string
	DiskGiB, BandwidthMbps            int
	Spot                              bool
}

type Launch struct {
	Spec
	Token, Name string
	UserData    []byte // unencoded cloud-init
	ReleaseAt   time.Time
}

type Instance struct {
	ID    string
	Name  string
	State string // pending, running, stopped, or missing
}

type Quote struct {
	HourlyMicros int64 // one million units per currency unit per hour
	Currency     string
	Scope        string // compute or instance
}

type Provider interface {
	Create(ctx context.Context, req Launch) (string, error)
	Describe(ctx context.Context, region, id string) (Instance, error)
	// Find recovers a successful creation after a lost response using the server-generated name or token.
	Find(ctx context.Context, region, name, token string) (Instance, error)
	SetRelease(ctx context.Context, region, id, name string, at time.Time) error
	Terminate(ctx context.Context, region, id, name string) error
	Price(ctx context.Context, spec Spec) (Quote, error)
}

func New(provider string, keys Credentials, client *http.Client) (Provider, error) {
	if keys.AccessKey == "" || keys.SecretKey == "" || client == nil {
		return nil, errors.New("incomplete cloud runner configuration")
	}
	switch provider {
	case Aliyun:
		return newAliyun(keys, client), nil
	case Tencent:
		return newTencent(keys, client), nil
	default:
		return nil, ErrUnsupported
	}
}
