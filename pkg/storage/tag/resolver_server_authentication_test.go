package tag_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	bb_grpc "github.com/buildbarn/bb-storage/pkg/grpc"
	"github.com/buildbarn/bb-storage/pkg/program"
	auth_pb "github.com/buildbarn/bb-storage/pkg/proto/auth"
	grpc_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/grpc"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type unusedResolver struct{}

func (unusedResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	return tag.SignedValue{}, false, status.Error(codes.NotFound, "Tag not found")
}

// TestResolverServerAuthentication checks that GetStorageState() is
// subject to the authentication policy of the gRPC server on which the
// resolver is registered, in the same way as ResolveTag() and all
// other storage RPCs. Storage frontends don't apply authorization
// beyond that policy to any of their RPCs.
func TestResolverServerAuthentication(t *testing.T) {
	storageState := tag_pb.GetStorageStateResponse_builder{
		Replicas: []*tag_pb.GetStorageStateResponse_Replica{
			tag_pb.GetStorageStateResponse_Replica_builder{
				IncarnationsHash: []byte{1, 2, 3},
			}.Build(),
		},
	}.Build()

	serve := func(t *testing.T, policy *grpc_pb.AuthenticationPolicy, test func(ctx context.Context, client tag_pb.ResolverClient)) {
		socketPath := filepath.Join(t.TempDir(), "frontend.sock")
		require.NoError(t, program.RunLocal(context.Background(), func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			if err := bb_grpc.NewServersFromConfigurationAndServe(
				[]*grpc_pb.ServerConfiguration{{
					ListenPaths:          []string{socketPath},
					AuthenticationPolicy: policy,
				}},
				func(s grpc.ServiceRegistrar) {
					tag_pb.RegisterResolverServer(
						s,
						tag.NewResolverServerWithStorageState(
							unusedResolver{},
							/* clusterWatermark = */ nil,
							func(ctx context.Context) (*tag_pb.GetStorageStateResponse, error) {
								return storageState, nil
							},
						),
					)
				},
				dependenciesGroup,
				/* grpcClientFactory = */ nil,
			); err != nil {
				return err
			}
			conn, err := grpc.NewClient("unix://"+socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				return err
			}
			defer conn.Close()
			test(ctx, tag_pb.NewResolverClient(conn))
			return nil
		}))
	}

	t.Run("Denied", func(t *testing.T) {
		serve(t, &grpc_pb.AuthenticationPolicy{
			Policy: &grpc_pb.AuthenticationPolicy_Deny{Deny: "Not authorized"},
		}, func(ctx context.Context, client tag_pb.ResolverClient) {
			_, err := client.GetStorageState(ctx, &emptypb.Empty{})
			require.Equal(t, codes.Unauthenticated, status.Code(err), err)
			_, err = client.ResolveTag(ctx, &tag_pb.ResolveTagRequest{})
			require.Equal(t, codes.Unauthenticated, status.Code(err), err)
		})
	})

	t.Run("Allowed", func(t *testing.T) {
		serve(t, &grpc_pb.AuthenticationPolicy{
			Policy: &grpc_pb.AuthenticationPolicy_Allow{Allow: &auth_pb.AuthenticationMetadata{}},
		}, func(ctx context.Context, client tag_pb.ResolverClient) {
			response, err := client.GetStorageState(ctx, &emptypb.Empty{})
			require.NoError(t, err)
			require.Equal(t, []byte{1, 2, 3}, response.GetReplicas()[0].GetIncarnationsHash())
		})
	})
}
