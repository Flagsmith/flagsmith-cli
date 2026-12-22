package cmd

import (
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/api"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/output"
)

// identityFlagView is the curated shape for a flag's state for one identity.
type identityFlagView struct {
	Feature    string `json:"feature"`
	Type       string `json:"type"`
	Identifier string `json:"identifier"`
	Enabled    bool   `json:"enabled"`
	Value      any    `json:"value"`
}

// useEdgeIdentities reports whether the project's identity overrides live on
// the edge (DynamoDB) endpoints rather than the core ones.
func useEdgeIdentities(cmd *cobra.Command, cred *activeCredential, projectID int) (bool, error) {
	project, err := cred.client().GetProject(cmd.Context(), projectID)
	if err != nil {
		return false, err
	}
	return project.UseEdgeIdentities, nil
}

// identityHandle is an identifier resolved once per invocation: the numeric
// id for core identities, the uuid for edge ones. found is false when the
// identity does not exist yet.
type identityHandle struct {
	id    int
	uuid  string
	found bool
}

// lookupIdentityOverride resolves an identifier and reads its override for a
// feature in one pass. A missing identity reports found=false with a nil
// override.
func lookupIdentityOverride(cmd *cobra.Command, cred *activeCredential, envKey string, featureID int, identifier string, edge bool) (identityHandle, *api.IdentityFeatureState, error) {
	if edge {
		uuid, found, err := cred.client().EdgeIdentityUUID(cmd.Context(), envKey, identifier)
		if err != nil || !found {
			return identityHandle{}, nil, err
		}
		override, err := cred.client().EdgeIdentityOverride(cmd.Context(), envKey, uuid, featureID)
		return identityHandle{uuid: uuid, found: true}, override, err
	}
	id, found, err := cred.client().IdentityByIdentifier(cmd.Context(), envKey, identifier)
	if err != nil || !found {
		return identityHandle{}, nil, err
	}
	override, err := cred.client().IdentityOverride(cmd.Context(), envKey, id, featureID)
	return identityHandle{id: id, found: true}, override, err
}

// readIdentityOverride returns an identity's override for a feature, or nil
// when the identity or the override does not exist.
func readIdentityOverride(cmd *cobra.Command, cred *activeCredential, envKey string, featureID int, identifier string, edge bool) (*api.IdentityFeatureState, error) {
	_, override, err := lookupIdentityOverride(cmd, cred, envKey, featureID, identifier, edge)
	return override, err
}

// nativeScalar converts a typed value into the native scalar the identity
// endpoints expect (they infer the type from the value, unlike update-flag).
func nativeScalar(v api.FeatureValue) (any, error) {
	switch v.Type {
	case "boolean":
		return v.Value == "true", nil
	case "integer":
		return strconv.Atoi(v.Value)
	default:
		return v.Value, nil
	}
}

// displayNative renders a native value for a confirmation line: strings
// quoted, other types bare.
func displayNative(v any) string {
	if s, ok := v.(string); ok {
		return strconv.Quote(s)
	}
	return fmt.Sprint(v)
}

func renderIdentityDetail(cmd *cobra.Command, feature *api.Feature, identifier string, fs *api.IdentityFeatureState) error {
	v := identityFlagView{
		Feature:    feature.Name,
		Type:       featureTypeLabel(feature.Type),
		Identifier: identifier,
		Enabled:    fs.Enabled,
		Value:      fs.Value,
	}
	return output.Render(cmd.OutOrStdout(), v, outputOpts(), func(w io.Writer) error {
		return output.Detail(w, []output.Field{
			{Label: "Feature", Value: v.Feature},
			{Label: "Type", Value: v.Type},
			{Label: "Identifier", Value: v.Identifier},
			{Label: "State", Value: boolState(v.Enabled)},
			{Label: "Value", Value: valueDisplay(v.Value)},
		})
	})
}

// runIdentityUpdate sets an identity override, reading the current state to fill
// the half the user did not change. It branches core vs edge on
// use_edge_identities.
func runIdentityUpdate(cmd *cobra.Command, cred *activeCredential, env api.Environment, projectID int, feature *api.Feature, identifier string, enable, disable, setValue bool) error {
	edge, err := useEdgeIdentities(cmd, cred, projectID)
	if err != nil {
		return err
	}
	handle, current, err := lookupIdentityOverride(cmd, cred, env.APIKey, feature.ID, identifier, edge)
	if err != nil {
		return err
	}

	// A new override inherits the environment default — enabled state and value
	// alike; an existing one keeps its current state.
	enabled := flagEnabled(feature.EnvironmentState)
	if current != nil {
		enabled = current.Enabled
	}
	if enable {
		enabled = true
	}
	if disable {
		enabled = false
	}

	var value any
	if current != nil {
		value = current.Value
	} else {
		value = currentScalar(feature.EnvironmentState) // inherit the environment default
	}
	if setValue {
		fv, err := inferFeatureValue(flagValueFlag, flagTypeFlag)
		if err != nil {
			return err
		}
		if value, err = nativeScalar(fv); err != nil {
			return err
		}
	}

	scope := fmt.Sprintf("identifier %s in environment %s", identifier, environmentLabel(env))
	errOut := cmd.ErrOrStderr()
	if ok, err := confirmed(cmd, fmt.Sprintf("Update %s for %s?", feature.Name, scope), "changed"); !ok || err != nil {
		return err
	}

	// Worked out from the state before the write, printed once it succeeds.
	undo, undoOK := undoIdentityMutation(cmd, feature.Name, identifier, current,
		flagMutation{enable: enable, disable: disable, setValue: setValue})

	if edge {
		err = cred.client().SetEdgeIdentityOverride(cmd.Context(), env.APIKey, identifier, feature.ID, enabled, value)
	} else {
		id := handle.id
		if !handle.found {
			if id, err = cred.client().CreateIdentity(cmd.Context(), env.APIKey, identifier); err != nil {
				return err
			}
		}
		fsID := 0
		if current != nil {
			fsID = current.ID
		}
		err = cred.client().SetIdentityOverride(cmd.Context(), env.APIKey, id, feature.ID, fsID, enabled, value)
	}
	if err != nil {
		return err
	}

	if setValue {
		output.Success(errOut, "Set %s to %s for %s", feature.Name, displayNative(value), scope)
	}
	if enable {
		output.Success(errOut, "Enabled %s for %s", feature.Name, scope)
	}
	if disable {
		output.Success(errOut, "Disabled %s for %s", feature.Name, scope)
	}
	printUndo(cmd, undo, undoOK)

	// The written override is fully known — both enabled and value were chosen
	// locally — so the detail renders without re-reading it.
	return renderIdentityDetail(cmd, feature, identifier, &api.IdentityFeatureState{Enabled: enabled, Value: value})
}

// runIdentityDelete removes an identity override, branching core vs edge.
func runIdentityDelete(cmd *cobra.Command, cred *activeCredential, env api.Environment, projectID int, name, identifier string) error {
	feature, err := requireFeature(cmd, cred, projectID, env, 0, name)
	if err != nil {
		return err
	}
	name = feature.Name // canonical for messages
	edge, err := useEdgeIdentities(cmd, cred, projectID)
	if err != nil {
		return err
	}

	// Resolve before confirming, so a missing identity or override is reported
	// instead of prompting to delete something that isn't there. The edge branch
	// has no equivalent pre-check; its API answers for itself.
	var handle identityHandle
	var override *api.IdentityFeatureState
	if !edge {
		if handle, override, err = lookupIdentityOverride(cmd, cred, env.APIKey, feature.ID, identifier, false); err != nil {
			return err
		}
		if !handle.found {
			return fmt.Errorf("identity %q not found in %s", identifier, environmentLabel(env))
		}
		if override == nil {
			return fmt.Errorf("%q has no override for identifier %q in %s", name, identifier, environmentLabel(env))
		}
	}

	scope := fmt.Sprintf("identifier %s in environment %s", identifier, environmentLabel(env))
	errOut := cmd.ErrOrStderr()
	if ok, err := confirmed(cmd, fmt.Sprintf("Delete %s override for %s?", name, scope), "changed"); !ok || err != nil {
		return err
	}

	if edge {
		err = cred.client().DeleteEdgeIdentityOverride(cmd.Context(), env.APIKey, identifier, feature.ID)
	} else {
		err = cred.client().DeleteIdentityOverride(cmd.Context(), env.APIKey, handle.id, override.ID)
	}
	if err != nil {
		return err
	}
	output.Success(errOut, "Deleted %s override for %s", name, scope)
	return nil
}
