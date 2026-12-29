// Package model contains the provider-independent scheduling contracts.
package model

import (
	"errors"
	"time"
)

var (
	ErrCapacity = errors.New("insufficient capacity")
	ErrRejected = errors.New("purchase rejected")
)

const BillingTraffic = "traffic"

type Pool struct {
	Name               string        `yaml:"name"`
	MinInstances       int           `yaml:"min_instances"`
	MaxInstances       int           `yaml:"max_instances"`
	RunnersPerInstance int           `yaml:"runners_per_instance"`
	IdleTimeout        time.Duration `yaml:"idle_timeout"`
	StartupTimeout     time.Duration `yaml:"startup_timeout"`
	MaxLifetime        time.Duration `yaml:"max_lifetime"`
	InstanceTypes      []string      `yaml:"instance_types"`
	Regions            []Region      `yaml:"regions"`
	SystemDisk         Disk          `yaml:"system_disk"`
	Pricing            Pricing       `yaml:"pricing"`
	BandwidthMbps      int64         `yaml:"bandwidth_mbps"`
	InternetBilling    string        `yaml:"internet_billing"`
}

// RunnerCapacity is the maximum number of assigned jobs for this pool.
func (p Pool) RunnerCapacity() int {
	return p.MaxInstances * max(1, p.RunnersPerInstance)
}

const (
	FourRunnerCapacity = 4
	MaxSlotJobDuration = 30 * time.Minute
)

type Region struct {
	Name            string            `yaml:"name"`
	ImageID         string            `yaml:"image_id"`
	VPCID           string            `yaml:"vpc_id"`
	SecurityGroupID string            `yaml:"security_group_id"`
	Subnets         map[string]string `yaml:"subnets"`
}
type Disk struct {
	SizeGB int64  `yaml:"size_gb"`
	Type   string `yaml:"type"`
}
type Pricing struct {
	Market         string  `yaml:"market"`
	Strategy       string  `yaml:"strategy"`
	MaxHourlyPrice float64 `yaml:"max_hourly_price"`
}
type Offer struct {
	SpotMaxPrice                                                  string
	Region, Zone, Type, ImageID, VPCID, SubnetID, SecurityGroupID string
	HourlyPrice                                                   float64
	Disk                                                          Disk
	BandwidthMbps                                                 int64
	InternetBilling                                               string  `json:",omitempty"`
	TrafficPricePerGB                                             float64 `json:",omitempty"`
}
type Request struct {
	Owner, Pool, Token string
	Expires            time.Time
	Offer              Offer
}
type Instance struct {
	ID, Owner, Pool, Token, Region, State string
	Expires                               time.Time
}

// Lease is the durable intent for exactly one machine. It never contains a JIT secret.
type Lease struct {
	Request
	ID                           string
	Phase                        string
	Runner                       string
	Created, Changed             time.Time
	MissingSince, UnhealthySince time.Time
	Discard                      bool                           // launch result unknown, never reuse this guest
	Capacity                     int                            `json:",omitempty"`
	Slots                        [FourRunnerCapacity]RunnerSlot `json:",omitzero"`
}

// SlotCount includes runner names whose registrations still need removal.
func (l Lease) SlotCount() int {
	count := 0
	for _, slot := range l.Slots {
		if slot.Name != "" {
			count++
		}
	}
	return count
}

// RunnerSlot records a runner in a multi-runner lease without its JIT secret.
type RunnerSlot struct {
	Name                    string
	Phase                   string
	Changed, UnhealthySince time.Time
}

const (
	Buying   = "buying"
	Booting  = "booting"
	Idle     = "idle"
	Starting = "starting"
	Waiting  = "waiting"
	Busy     = "busy"
	Cleaning = "cleaning"
	Serving  = "serving"
	Draining = "draining"
	Failed   = "failed"
	Removing = "removing"
	Deleting = "deleting"
	Retired  = "retired"
)
