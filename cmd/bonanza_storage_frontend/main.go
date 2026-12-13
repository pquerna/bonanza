package main

import (
	"context"
	"os"
	"time"

	"bonanza.build/pkg/proto/configuration/bonanza_storage_frontend"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_local "bonanza.build/pkg/storage/object/local"
	object_metrics "bonanza.build/pkg/storage/object/metrics"
	object_mirrored "bonanza.build/pkg/storage/object/mirrored"
	object_readcaching "bonanza.build/pkg/storage/object/readcaching"
	object_sharded "bonanza.build/pkg/storage/object/sharded"
	"bonanza.build/pkg/storage/tag"
	tag_grpc "bonanza.build/pkg/storage/tag/grpc"
	tag_keyfilter "bonanza.build/pkg/storage/tag/keyfilter"
	tag_leaserenewing "bonanza.build/pkg/storage/tag/leaserenewing"
	tag_mirrored "bonanza.build/pkg/storage/tag/mirrored"
	tag_sharded "bonanza.build/pkg/storage/tag/sharded"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/global"
	bb_grpc "github.com/buildbarn/bb-storage/pkg/grpc"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func main() {
	program.RunMain(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if len(os.Args) != 2 {
			return status.Error(codes.InvalidArgument, "Usage: bonanza_storage_frontend bonanza_storage_frontend.jsonnet")
		}
		var configuration bonanza_storage_frontend.ApplicationConfiguration
		if err := util.UnmarshalConfigurationFromFile(os.Args[1], &configuration); err != nil {
			return util.StatusWrapf(err, "Failed to read configuration from %s", os.Args[1])
		}
		lifecycleState, grpcClientFactory, err := global.ApplyConfiguration(configuration.GetGlobal(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to apply global configuration options")
		}

		watermarkPollInterval := configuration.GetWatermarkPollInterval()
		if err := watermarkPollInterval.CheckValid(); err != nil {
			return util.StatusWrap(err, "Invalid watermark poll interval")
		}
		objectStoreA, tagStoreA, err := createShardsForReplica(grpcClientFactory, "replica_a", configuration.GetShardsReplicaA(), watermarkPollInterval.AsDuration(), configuration.GetTagKeyFilterRefreshInterval().AsDuration(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to create storage shards for replica A")
		}
		if len(configuration.GetShardsReplicaB()) == 0 {
			// Only a single replica. Don't perform any mirroring.
			if err := serve(ctx, &configuration, grpcClientFactory, siblingsGroup, dependenciesGroup, objectStoreA, objectStoreA, tagStoreA, tagStoreA); err != nil {
				return err
			}
			lifecycleState.MarkReadyAndWait(siblingsGroup)
			return nil
		}

		// Combine mirrored replicas together.
		objectStoreB, tagStoreB, err := createShardsForReplica(grpcClientFactory, "replica_b", configuration.GetShardsReplicaB(), watermarkPollInterval.AsDuration(), configuration.GetTagKeyFilterRefreshInterval().AsDuration(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to create storage shards for replica B")
		}
		if err := serve(
			ctx,
			&configuration,
			grpcClientFactory,
			siblingsGroup,
			dependenciesGroup,
			object_mirrored.NewDownloader(objectStoreA, objectStoreB),
			object_mirrored.NewUploader(objectStoreA, objectStoreB),
			tag_mirrored.NewResolver(tagStoreA, tagStoreB),
			tag_mirrored.NewUpdater(tagStoreA, tagStoreB),
		); err != nil {
			return err
		}
		lifecycleState.MarkReadyAndWait(siblingsGroup)
		return nil
	})
}

// replicaWatermarkPollers contains the watermark pollers of all
// replicas, so that the state of storage can be reported to clients
// that cache resolved tags.
//
// TODO: This is a global in the prototype, to keep the change small.
var replicaWatermarkPollers []*object_grpc.WatermarkPoller

// getStorageState returns the watermark and the incarnations hash of
// each replica.
func getStorageState(ctx context.Context) (*tag_pb.GetStorageStateResponse, error) {
	replicas := make([]*tag_pb.GetStorageStateResponse_Replica, 0, len(replicaWatermarkPollers))
	for _, poller := range replicaWatermarkPollers {
		watermark, incarnationsHash, err := poller.GetClusterState(ctx)
		if err != nil {
			return nil, err
		}
		replicas = append(replicas, tag_pb.GetStorageStateResponse_Replica_builder{
			Watermark:        watermark,
			IncarnationsHash: incarnationsHash,
		}.Build())
	}
	return tag_pb.GetStorageStateResponse_builder{
		Replicas: replicas,
	}.Build(), nil
}

// serve exposes the provided object and tag stores via gRPC. It is
// generic with respect to the type of lease, so that it can be used
// both with a single replica and with mirrored replicas.
func serve[TLease any](
	ctx context.Context,
	configuration *bonanza_storage_frontend.ApplicationConfiguration,
	grpcClientFactory bb_grpc.ClientFactory,
	siblingsGroup, dependenciesGroup program.Group,
	objectDownloader object.Downloader[object.GlobalReference],
	objectUploader object.Uploader[object.GlobalReference, TLease],
	baseTagResolver tag.Resolver[object.Namespace],
	tagUpdater tag.Updater[object.Namespace, TLease],
) error {
	maximumUnfinalizedParentsLimitConfiguration := configuration.GetMaximumUnfinalizedParentsLimit()
	if maximumUnfinalizedParentsLimitConfiguration == nil {
		return status.Error(codes.InvalidArgument, "No maximum unfinalized parents limit provided")
	}
	maximumUnfinalizedParentsLimit := object.NewLimit(maximumUnfinalizedParentsLimitConfiguration)
	objectStoreSemaphore := semaphore.NewWeighted(configuration.GetObjectStoreConcurrency())

	if localObjectStoreConfiguration := configuration.GetLocalObjectStore(); localObjectStoreConfiguration != nil {
		localObjectStore, err := object_local.NewStoreFromConfiguration(
			dependenciesGroup,
			localObjectStoreConfiguration,
			/* leaseTracking = */ nil,
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to create local object store")
		}
		objectDownloader = object_readcaching.NewDownloader(
			objectDownloader,
			localObjectStore,
		)
	}

	tagResolver := tag_leaserenewing.NewResolver(
		tag.NewStore(baseTagResolver, tagUpdater),
		objectUploader,
		objectStoreSemaphore,
		maximumUnfinalizedParentsLimit,
	)
	dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		for tagResolver.ProcessSingleObject(ctx) {
		}
		return nil
	})

	if err := bb_grpc.NewServersFromConfigurationAndServe(
		configuration.GetGrpcServers(),
		func(s grpc.ServiceRegistrar) {
			// Services for downloading DAGs.
			object_pb.RegisterDownloaderServer(
				s,
				object.NewDownloaderServer(objectDownloader),
			)
			tag_pb.RegisterResolverServer(
				s,
				tag.NewResolverServerWithStorageState(tagResolver, nil, getStorageState),
			)

			// Services for uploading DAGs.
			dag_pb.RegisterUploaderServer(
				s,
				dag.NewUploaderServer(
					objectUploader,
					objectStoreSemaphore,
					tagUpdater,
					configuration.GetMaximumUnfinalizedDagsCount(),
					maximumUnfinalizedParentsLimit,
				),
			)
		},
		siblingsGroup,
		grpcClientFactory,
	); err != nil {
		return util.StatusWrap(err, "gRPC server failure")
	}
	return nil
}

func createShardsForReplica(grpcClientFactory bb_grpc.ClientFactory, replicaName string, shards map[string]*bonanza_storage_frontend.ApplicationConfiguration_Shard, watermarkPollInterval time.Duration, tagKeyFilterRefreshInterval time.Duration, dependenciesGroup program.Group) (object.Store[object.GlobalReference, []byte], tag.Store[object.Namespace, []byte], error) {
	// Create gRPC clients for each shard.
	shardNames := make([]string, 0, len(shards))
	weightedShards := make([]object_sharded.WeightedShard, 0, len(shards))
	grpcClients := make([]grpc.ClientConnInterface, 0, len(shards))
	uploaderClients := make([]object_pb.UploaderClient, 0, len(shards))
	pollerShards := make([]object_grpc.WatermarkPollerShard, 0, len(shards))
	for key, shard := range shards {
		grpcClient, err := grpcClientFactory.NewClientFromConfiguration(shard.GetClient(), dependenciesGroup)
		if err != nil {
			return nil, nil, util.StatusWrapf(err, "Failed to create gRPC client for shard with key %#v", key)
		}

		shardNames = append(shardNames, key)
		weightedShards = append(weightedShards, object_sharded.WeightedShard{
			Key:    []byte(key),
			Weight: shard.GetWeight(),
		})
		grpcClients = append(grpcClients, grpcClient)
		uploaderClient := object_pb.NewUploaderClient(grpcClient)
		uploaderClients = append(uploaderClients, uploaderClient)
		pollerShards = append(pollerShards, object_grpc.WatermarkPollerShard{
			Name:   key,
			Weight: shard.GetWeight(),
			Client: uploaderClient,
		})
	}

	// Leases of objects need to be checked against the highest
	// watermark of all shards in the replica. Poll the watermarks
	// and incarnations of all shards while requests that need them
	// are sent, and forward them to all shards.
	replicaWatermark := object_grpc.NewWatermarkPoller(
		pollerShards,
		clock.SystemClock,
		watermarkPollInterval,
		util.DefaultErrorLogger,
	)
	replicaWatermarkPollers = append(replicaWatermarkPollers, replicaWatermark)
	dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		replicaWatermark.Run(ctx)
		return nil
	})

	// Create object & tag stores for each shard.
	objectDownloaders := make([]object.Downloader[object.GlobalReference], 0, len(shards))
	objectUploaders := make([]object.Uploader[object.GlobalReference, []byte], 0, len(shards))
	tagResolvers := make([]tag.Resolver[object.Namespace], 0, len(shards))
	tagUpdaters := make([]tag.Updater[object.Namespace, []byte], 0, len(shards))
	for i, grpcClient := range grpcClients {
		backend := replicaName + "/" + shardNames[i]
		objectDownloaders = append(objectDownloaders, object_metrics.NewDownloader(
			object_grpc.NewDownloader(
				object_pb.NewDownloaderClient(grpcClient),
			),
			clock.SystemClock,
			backend,
		))
		objectUploaders = append(objectUploaders, object_metrics.NewUploader(
			object_grpc.NewUploader(
				uploaderClients[i],
				replicaWatermark.GetLeaseValidationContextSource(i),
			),
			clock.SystemClock,
			backend,
		))
		var tagResolver tag.Resolver[object.Namespace] = tag_grpc.NewStreamingResolver(
			tag_pb.NewResolverClient(grpcClient),
			replicaWatermark.GetLeaseValidationContextSource(i),
			/* verifySignatures = */ tag.GetPrototypeVerificationMode().VerifySignaturesInFrontend(),
		)
		var tagUpdater tag.Updater[object.Namespace, []byte] = tag_grpc.NewStreamingUpdater(
			tag_pb.NewUpdaterClient(grpcClient),
			replicaWatermark.GetLeaseValidationContextSource(i),
		)
		if tagKeyFilterRefreshInterval > 0 {
			// Answer lookups of tags the shard certainly
			// does not store without contacting it.
			shardFilter := tag_keyfilter.NewShardFilter(tag_pb.NewResolverClient(grpcClient))
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				shardFilter.RefreshPeriodically(ctx, clock.SystemClock, tagKeyFilterRefreshInterval, util.DefaultErrorLogger)
				return nil
			})
			tagResolver = tag_keyfilter.NewFilteringResolver(tagResolver, shardFilter)
			tagUpdater = tag_keyfilter.NewFilteringUpdater(tagUpdater, shardFilter)
		}
		tagResolvers = append(tagResolvers, tagResolver)
		tagUpdaters = append(tagUpdaters, tagUpdater)
	}

	// If we have multiple stores, instantiate the sharded backend.
	switch len(shards) {
	case 0:
		return nil, nil, status.Error(codes.InvalidArgument, "No shards provided")
	case 1:
		return object.NewStore(objectDownloaders[0], objectUploaders[0]),
			tag.NewStore(tagResolvers[0], tagUpdaters[0]),
			nil
	default:
		picker := object_sharded.NewWeightedRendezvousPicker(weightedShards)
		return object.NewStore(
				object_sharded.NewDownloader(objectDownloaders, shardNames, picker),
				object_sharded.NewUploader[object.GlobalReference, []byte](objectUploaders, shardNames, picker),
			),
			tag.NewStore(
				tag_sharded.NewResolver(tagResolvers, shardNames, picker),
				tag_sharded.NewUpdater[object.Namespace, []byte](tagUpdaters, shardNames, picker),
			),
			nil
	}
}
