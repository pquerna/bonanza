local statePath = std.extVar('STATE_PATH');
local replica = std.extVar('REPLICA');
local shard = std.extVar('SHARD');

{
  grpcServers: [{
    listenPaths: ['%s/bonanza_storage_shard_%s%s.sock' % [statePath, replica, shard]],
    authenticationPolicy: { allow: {} },
  }],

  local dataPath = '%s/bonanza_storage_shard_%s%s' % [statePath, replica, shard],

  localObjectStore: {
    referenceLocationMap: {
      onBlockDevice: { file: {
        path: dataPath + '/reference_location_map',
        // Must hold an entry for every object in the location blob
        // map. Entries are lossy, so leave plenty of headroom: a cold
        // build of Bonanza itself writes millions of objects per shard.
        sizeBytes: 4e8,
      } },
      maximumGetAttempts: 16,
      maximumPutAttempts: 64,
    },

    locationBlobMapOnBlockDevice: { file: {
      path: dataPath + '/location_blob_map',
      sizeBytes: 1e10,
    } },

    oldRegionSizeRatio: 1,
    currentRegionSizeRatio: 1,
    newRegionSizeRatio: 3,

    persistent: {
      stateDirectoryPath: dataPath + '/persistent_state',
      minimumEpochInterval: '300s',
    },
  },

  leasesMap: {
    onBlockDevice: { file: {
      path: dataPath + '/leases',
      // About 4M records of 49 bytes each.
      sizeBytes: 2e8,
    } },
    maximumGetAttempts: 16,
    maximumPutAttempts: 64,
  },
  leaseRenewalFraction: 0.5,
  tagKeyFilterSizeBytes: 1024 * 1024,
  watermarkLookahead: '60s',
  maximumConcurrentUploadsPerStream: 100,

  tagsMap: {
    onBlockDevice: { file: {
      path: dataPath + '/tags',
      sizeBytes: 1e8,
    } },
    maximumGetAttempts: 16,
    maximumPutAttempts: 64,
  },
}
