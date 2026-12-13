package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/reflection"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestFrontierKeyTypes(t *testing.T) {
	// Every key type that is part of the frontier must exist, as
	// misspelled names would silently be ignored.
	registry := util.Must(reflection.NewRegistry(model_analysis_pb.AnalysisFileDescriptor))
	for _, tier := range frontierTiers {
		for _, keyType := range tier.KeyTypes {
			_, ok := registry.FindMessageByName(keyType)
			require.True(t, ok, "Key type %s does not exist", keyType)
		}
	}
	require.NotNil(t, Frontier)
	require.Len(t, Frontier.GetNeverNestedKeyTypesHash(), 32)
}
