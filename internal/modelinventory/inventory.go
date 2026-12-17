// Package modelinventory derives canonical resident-model instances from a
// cluster snapshot without adding lifecycle or ownership claims.
package modelinventory

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

// FromSnapshot builds a deterministic inventory from observed resident model
// facts. Repeated rows for the same node, engine, model, and port collapse to
// one instance.
func FromSnapshot(snap *models.ClusterSnapshot, source string) models.ModelInventory {
	inventory := models.ModelInventory{
		Source:    strings.TrimSpace(source),
		Instances: []models.ModelInstance{},
	}
	if snap == nil {
		return inventory
	}

	inventory.ObservedAt = snap.Timestamp
	inventory.Warnings = append([]models.Warning(nil), snap.Warnings...)
	if snap.Publication != nil {
		inventory.PublicationID = snap.Publication.ID
	}
	byID := make(map[string]models.ModelInstance)
	for _, node := range snap.Nodes {
		nodeIdentity := nodeIdentityOf(node)
		for _, resident := range node.ResidentModels {
			instance := models.ModelInstance{
				ID:                instanceID(nodeIdentity, resident.Runtime, resident.Name, resident.Port),
				GenerationID:      generationID(nodeIdentity, resident),
				Model:             resident.Name,
				Engine:            resident.Runtime,
				Node:              node.Name,
				NodeStatus:        node.Status,
				State:             models.ModelInstanceResident,
				Port:              resident.Port,
				Processor:         resident.Processor,
				Source:            resident.Source,
				WeightSizeMB:      resident.WeightSizeMB,
				SizeRAMMB:         resident.SizeRAMMB,
				SizeVRAMMB:        resident.SizeVRAMMB,
				PID:               resident.PID,
				Executable:        resident.Executable,
				ProcessOwner:      resident.ProcessOwner,
				ProcessStartToken: resident.ProcessStartToken,
				ExpiresAt:         resident.ExpiresAt,
				WarmthScore:       resident.WarmthScore,
				SupervisorType:    resident.SupervisorType,
				SupervisorUnit:    resident.SupervisorUnit,
				GPUIndices:        append([]int(nil), resident.GPUIndices...),
				ObservedAt:        runtimeObservation(node),
			}
			byID[instance.ID] = instance
		}
	}

	for _, instance := range byID {
		inventory.Instances = append(inventory.Instances, instance)
	}
	sort.Slice(inventory.Instances, func(i, j int) bool {
		left, right := inventory.Instances[i], inventory.Instances[j]
		if left.Node != right.Node {
			return left.Node < right.Node
		}
		if left.Model != right.Model {
			return left.Model < right.Model
		}
		if left.Engine != right.Engine {
			return left.Engine < right.Engine
		}
		if left.Port != right.Port {
			return left.Port < right.Port
		}
		return left.ID < right.ID
	})
	return inventory
}

// nodeIdentityOf prefers the observed stable machine ID over the config name,
// so instance IDs survive a node rename.
func runtimeObservation(node models.NodeFacts) time.Time {
	return node.RuntimeEvidence.ObservedAt
}

func nodeIdentityOf(node models.NodeFacts) string {
	if node.Identity != nil {
		if id := models.NormalizeStableID(node.Identity.StableID); id != "" {
			return id
		}
	}
	return strings.TrimSpace(node.Name)
}

func instanceID(nodeIdentity, engine, model string, port int) string {
	parts := []string{
		"axis-model-instance-v1",
		strings.TrimSpace(nodeIdentity),
		strings.ToLower(strings.TrimSpace(engine)),
		strings.TrimSpace(model),
		strconv.Itoa(port),
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "mi-" + hex.EncodeToString(digest[:12])
}

func generationID(nodeIdentity string, resident models.ResidentModel) string {
	nodeIdentity = strings.TrimSpace(nodeIdentity)
	executable := strings.TrimSpace(resident.Executable)
	startToken := strings.TrimSpace(resident.ProcessStartToken)
	if nodeIdentity == "" || resident.PID <= 0 || executable == "" || startToken == "" {
		return ""
	}
	parts := []string{
		"axis-model-generation-v1",
		nodeIdentity,
		strings.ToLower(strings.TrimSpace(resident.Runtime)),
		strconv.Itoa(resident.PID),
		executable,
		startToken,
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "mg-" + hex.EncodeToString(digest[:12])
}
