package daemon

import (
	"fmt"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

const EngineIntentMetadataPath = "/snapshot/meta?intent=engine-selection"

type EngineIntentMetadata struct {
	PublicationID   string `json:"publication_id"`
	AdmissionDigest string `json:"admission_digest"`
}

// EngineIntentMeta compares the frozen publication with current persisted
// commitments. It is independent of the legacy Meta fallback to mutable state.
func (d *Daemon) EngineIntentMeta() (EngineIntentMetadata, error) {
	meta := d.metaPublished.Load()
	snapshot := d.snapshotPublished.Load()
	if d.ledger == nil || d.ledger.IsIssuer() || meta == nil || !meta.ready || meta.lastError != "" ||
		snapshot == nil || snapshot.Publication == nil || meta.publicationID != snapshot.Publication.ID {
		return EngineIntentMetadata{}, fmt.Errorf("healthy daemon publication and reservation authority required")
	}
	frozen := snapshot.Publication.Ledger.Admission
	if !snapshot.Publication.Ledger.Available || frozen == nil || frozen.Digest == "" {
		return EngineIntentMetadata{}, fmt.Errorf("publication has no verified reservation admission evidence")
	}
	current, err := reservation.ReadAdmission()
	if err != nil || !knownReservationNames(snapshot, current) {
		return EngineIntentMetadata{}, fmt.Errorf("current persisted admission is unavailable")
	}
	if d.metaPublished.Load() != meta || d.snapshotPublished.Load() != snapshot {
		return EngineIntentMetadata{}, fmt.Errorf("publication changed during admission read")
	}
	if current.Digest != frozen.Digest {
		return EngineIntentMetadata{}, fmt.Errorf("committed capacity changed since publication")
	}
	return EngineIntentMetadata{PublicationID: snapshot.Publication.ID, AdmissionDigest: current.Digest}, nil
}

// publicationAdmission keeps an unavailable admission view separate from the
// existing legacy reservation overlay. A prior ledger may have an unbound
// lease, or a still-charged physical target may be absent from this snapshot.
func publicationAdmission(snapshot *models.ClusterSnapshot) *models.PublicationAdmission {
	if snapshot == nil {
		return nil
	}
	admission, err := reservation.ReadAdmission()
	if err != nil || !knownReservationNames(snapshot, admission) {
		return nil
	}
	observed := make(map[string]struct{}, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		if node.Identity != nil && node.ReservationTargetID != "" &&
			node.ReservationTargetID == models.NormalizeStableID(node.Identity.StableID) {
			observed[node.ReservationTargetID] = struct{}{}
		}
	}
	for target := range admission.Nodes {
		if _, found := observed[target]; !found {
			return nil
		}
	}
	return admission
}

func knownReservationNames(snapshot *models.ClusterSnapshot, admission *models.PublicationAdmission) bool {
	for _, name := range admission.ReservationNames {
		if snapshot.ReservationTargets[name] == "" {
			return false
		}
	}
	return true
}
