# shellcheck shell=bash
# The variables it sets are read by whoever sources it.
# shellcheck disable=SC2034
# compat-shards.sh: what each shard of ci.yml's compat job starts and runs,
# written down once and sourced by that job and by scripts/verify-local.sh,
# the same flow on a developer's machine (#705). test/repo fails when the
# job's matrix and COMPAT_SHARDS differ, or when the job sets these lists
# itself. Bash 3.2 compatible: macOS runs it.
#
# The compatibility suite runs as seven shards, each an instance with only
# its services and only their CLOUDBURROW_TEST_* variables exported, so the
# tests for the other shards skip by the gating a developer's partial
# instance gets, not by a maintained list of names (#565). The membership
# follows the tests:
#   storage:   storage, pubsub, and every service the reset, seed,
#              Terraform-wrapper and scheduler tests reach in the same test
#              (tasks, secretmanager, scheduler), and logging for the
#              Cloud Tasks dispatch log (#1256, as TASKS_LOGGING, so the
#              Logging suite stays in served), plus the Python suite, the
#              hooks and seed fixtures and the logs check, and the Secret
#              Manager, Cloud Tasks, Cloud Scheduler and in-cluster Storage
#              restart probes, and Resource Manager, which every instance
#              serves, for TestOneProjectNumberEverywhere, which compares
#              its project number with Cloud Storage's service agent;
#   served:    the remaining CloudBurrow-served APIs (kms, logging,
#              privateca, gke) and the
#              KMS restart probe, with Resource Manager as
#              LOGGING_RESOURCEMANAGER for the Logging folder tests and
#              Service Usage as GKE_SERVICEUSAGE for gcloud container; the
#              Kubernetes Engine API's tests make kind clusters beside the
#              instance's (about 5 minutes on a laptop, and 20 GiB free,
#              which ci.yml makes room for), and its console test runs in
#              this shard's browser step;
#   run:       Cloud Run with its Knative install; secretmanager too, for
#              the two tests that read a secret from a revision, so its
#              tests run here and in storage;
#   scale:     the tests that take minutes each, split from run, which
#              outgrew 60 minutes when its CPU-scaling tests began to pass
#              (#1821, main run 44377266506: 3,766 s of tests): Cloud Run's
#              autoscaling and manual-scaling tests (1,240 s), the
#              prediction containers' (292 s, 244 of them the startup
#              failure) and Secret Manager's 2,000 versions (286 s here,
#              422 s in storage, which ran it too). They read Cloud Run and
#              Secret Manager as SCALE_RUN and SCALE_SECRETS, which no other
#              shard exports, and this shard exports neither RUN nor
#              SECRETS, so each runs once: about 31 minutes here, and about
#              32 left in run and 26 in storage;
#   emulators: the upstream emulators but Memorystore, and their restart
#              probes;
#   memorystore: Memorystore for Redis, Redis Cluster and Valkey, with
#              Cloud Storage for the exports and imports and Cloud KMS as
#              CMEK_KMS for the customer-managed keys, and its restart
#              probes: about 28 of the 60 minutes go test allows, split from
#              the emulators shard, which outgrew them (#1568, main run
#              39068203270: 3,593 s of tests, half of them Memorystore's);
#   sql:       Cloud SQL for PostgreSQL and MySQL, the Cloud SQL Admin API
#              over them and the Backup and DR Service over their backups,
#              with Cloud Storage for the imports and exports, and the Cloud
#              SQL restart probes: the slowest suites of what was the
#              emulators shard, which passed 45m with them (#1472).
# An eighth, acceptance, runs no compat test: storage, pubsub and run, for
# the acceptance workflow (test/e2e) and test/k8s (#596).
# An eighth, iam, starts its instance with `up --iam-enforcement=on`
# (UP_FLAGS) and runs only the enforcement tests (COMPAT_RUN,
# ^TestIAMEnforcement), which skip on every other shard's instance, as
# those run with enforcement off (#1879): Cloud Storage, Pub/Sub, Cloud
# Tasks, Secret Manager, Cloud KMS, Cloud Run (for run.routes.invoke,
# iam.serviceAccounts.actAs and, since the sixth round, its admin API and
# Cloud Functions, Artifact Registry and Cloud Build on its port), Cloud
# Scheduler, Workflows, Cloud Logging, Cloud Monitoring, Memorystore, the
# Cloud SQL Admin API, Certificate Authority Service, Kubernetes Engine,
# Compute Engine, API Keys, Service Usage and BigQuery (for Pub/Sub's
# BigQuery subscriptions, #1998).

# An eleventh, crossservice (cross alone was the cross-compile job's
# name in ci.yml), is the run shard's instance again for
# COMPAT_CROSSSERVICE_TESTS, which the run shard skips: Eventarc's tests and
# Artifact Registry's cleanup policies, split from run when it reached its
# 60m (main run 44740769561), Cloud Run's own and gcloud's and Terraform's
# of Cloud Run and Cloud Functions, when it reached its 90m (44905534820), and the tests that need services no other
# shard exports together (Cloud Storage with BigQuery, Cloud KMS or Cloud
# Logging; Pub/Sub or Firestore with BigQuery and Service Usage).

# A tenth, sqlreplicas, is the sql shard's instance again for the Cloud SQL
# tests that make replicas, standbys and external primaries
# (COMPAT_SQL_REPLICA_TESTS), which the sql shard skips (COMPAT_SKIP): the
# sql shard took 3,185 s of its 60m in main run 44617241748 and passed 60m
# in 44645694075 (no test hung; TestTerraformSQLProvisionScript had run
# 16 s), and these 28 tests are 1,666 s of its 3,260.
#
# And alloydb, the sql shard's instance a third time, for the AlloyDB and
# Database Migration Service tests (COMPAT_SQL_ALLOYDB_TESTS), which the sql
# shard skips too: Landing 170's Database Migration Service tests (#2252,
# #2257), about 490 s, took the sql shard past its 60m in run 45935899624
# (128 of its tests run, TestGcloudSQLConnectInContainer cut off at 47 s),
# and sqlreplicas had about 15 minutes to spare. The AlloyDB tests are
# about 600 s more.

# An eleventh, localai, is an instance of a -tags onnx build (make
# build-onnx, run with ONNXRUNTIME_LIB) started with the pinned Gemma 4 E2B
# generation model (--local-ai-model, the LiteRT-LM runtime image `make
# litert-lm` builds) and --local-ai-embeddings (EmbeddingGemma's community
# ONNX conversion), for the compat tests that need the local generation or
# embedding runtime (#1985), which skip on every other shard's instance:
# Vertex AI's generation and embeddings, BigQuery's AI and ML functions over
# them, ML.ANNOTATE_IMAGE's MediaPipe models, Document AI's Tesseract and
# Speech-to-Text's whisper.cpp, which the same endpoint serves, Agent
# Platform's TensorBoard, Feature Store and RAG Engine (#2402: RAG corpora
# embed with the local model, feature views sync from BigQuery), and BigQuery
# ML's imported ONNX models, which only an onnx build runs. COMPAT_RUN is
# that list alone, so the BigQuery and Cloud Storage suites, whose endpoints
# these tests read too, stay in their shards. The model's path is
# CLOUDBURROW_LOCALAI_MODEL, which ci.yml fetches by its pin
# (scripts/localai-models.sh) and verify-local.sh requires. #2623 part 3's
# v1beta1 twins of the #2402 tests and of EmbedContent read the embedding
# endpoint too, and ran in no shard until tools/surface's check of the
# tests CI runs found them (#2623 part 5).
COMPAT_LOCALAI_TEST_NAMES="
  AgentPlatformTensorboard2402 AgentPlatformFeatureStore2402 AgentPlatformRAGEngine2402
  AgentPlatformTensorboardV1Beta1_2623 AgentPlatformFeatureStoreV1Beta1_2623 AgentPlatformRAGEngineV1Beta1_2623
  EmbedContentThroughTheV1Beta1PredictionClient2623
  GcloudAgentPlatformTensorboards2402 TerraformAgentPlatform2402 PythonAgentPlatform2402
  BigQueryAIAgg BigQueryAICountTokens BigQueryAIEmbed BigQueryAIGenerate
  BigQueryAIGenerateStructured BigQueryAIManagedFunctions
  BigQueryAutonomousEmbeddingsAndAISearch
  BigQueryConnectionGroupMembers1812 BigQueryMLAnnotateImage
  BigQueryMLAnnotateImageDetections BigQueryMLAnnotateImageLabels
  BigQueryMLImportedONNXModel BigQueryMLImportedONNXModelOverImages
  BigQueryMLProcessDocument BigQueryMLProcessDocumentLongPDF
  BigQueryMLTranscribeAMR BigQueryMLTranscribeLongMP3 BigQueryMLTranscribeStereoMP3
  DocumentAIFormParserAndExtractors DocumentAILayoutParserOffice
  SpeechFeatureMatrix2127 SpeechV1Channels2131Recognize
  SpeechV1Channels2131LongRunning SpeechV1Channels2131Streaming
  SpeechV1Channels2131Diarization
  BigQueryMLTensorFlowImportGenerated BigQueryMLTensorFlowKeras BigQueryMLTensorFlowRuntime
  BigQueryMLRemoteConnectionPermissions BigQueryMLRemoteDefaultConnection
  BigQueryMLRemoteGenerateEmbedding BigQueryMLRemoteGenerateText
  BigQueryMLRemoteGenerationOptions BigQueryMLTranscribe
  BigQueryMLTranscribeChannelsAndNormalization
  BigQueryMLTranslate BigQueryMLUnderstandText
  BigQueryObjectRefAIFunctions BigQueryObjectRefEmbeddingsAndSearch
  BigQueryVectorSearchAutonomousEmbeddings
  CachedContentsThroughTheOfficialSDK
  ConsoleEmbeddingsPlaygroundMatchesTheOfficialSDK
  ConsoleLocalModelsLoadEmbedUnload
  ConsoleLocalModelsUnloadDeleteDownloadLoad
  CountTokensAndComputeTokensThroughTheOfficialSDK DocumentAIBatchProcess
  DocumentAIBatchShardsAndFieldMask DocumentAICustomProcessorsThroughTheOfficialClients
  DocumentAICustomSplitterThroughTheOfficialClient
  DocumentAIEvaluationsAndReview
  DocumentAIProcessorVersions DocumentAIProcessors
  TerraformDocumentAIProcessorDefaultVersion
  EmbedContentEmbeds16KVideoThroughThePredictionClient
  EmbedContentEmbeds2And5BitADPCMAndMP3WAVsThroughThePredictionClient
  EmbedContentEmbedsADPCMWAVAndLosslessAndMultichannelTracksThroughThePredictionClient
  EmbedContentEmbedsAFullParametricStereoTrackThroughThePredictionClient
  EmbedContentEmbedsAVIFThroughThePredictionClient
  EmbedContentEmbedsAVideosAudioTrackThroughThePredictionClient
  EmbedContentEmbedsArithmeticAnd12BitJPEGThroughThePredictionClient
  EmbedContentEmbedsAudioThroughThePredictionClient
  EmbedContentEmbedsG726WAVThroughThePredictionClient
  EmbedContentEmbedsGSM610WAVThroughThePredictionClient
  EmbedContentEmbedsHEICAndAnimatedWebPThroughThePredictionClient
  EmbedContentEmbedsImagesThroughThePredictionClient
  EmbedContentEmbedsMP3ThroughThePredictionClient
  EmbedContentEmbedsMPEG25MP3ThroughThePredictionClient
  EmbedContentEmbedsMPEGLayerIAndJointStereoWAVThroughThePredictionClient
  EmbedContentEmbedsMPEGLayerIIWAVThroughThePredictionClient
  EmbedContentEmbedsMultichannelWAVAndGrayVideoThroughThePredictionClient
  EmbedContentEmbedsSurroundAACAndG711TracksAnd3BitADPCMThroughThePredictionClient
  EmbedContentEmbedsVP9AndAV1ThroughThePredictionClient
  EmbedContentEmbedsVideoAndPDFThroughThePredictionClient
  EmbedContentEmbedsWebPAndBMPThroughThePredictionClient
  EmbedContentThroughThePredictionClient
  EmbeddingGemmaThroughTheOfficialSDK
  EmbeddingGemmaThroughThePredictionClient
  GenerateContentCandidateCountThroughTheOfficialSDK
  GenerateContentFunctionCallingRoundTripThroughTheOfficialSDK
  GenerateContentImagePartThroughTheOfficialSDK
  GenerateContentLogprobsTopCandidatesThroughTheOfficialSDK
  GenerateContentLogprobsWithOtherFeaturesThroughTheOfficialSDK
  GenerateContentMultiTurnChatThroughTheOfficialSDK
  GenerateContentResponseLogprobsThroughTheOfficialSDK
  GenerateContentThinkingConfigThroughTheOfficialSDK
  GenerateContentThroughTheOfficialSDK
  GenerationNeverUsesApplicationDefaultCredentials
  GenerationWithTheExportedCredentials
  MultimodalEmbeddingPredictThroughThePredictionClient
  ModelGardenDeploysAHubModelOnTheCluster ModelGardenDeploysAGGUFModelOnLlamaCpp
  TerraformAgentPlatformModelGardenDeployment
  ModelGardenDeploysOnHuggingFacePyTorchInference ModelGardenDeploysAnONNXModel
  ModelGardenDeploysAnMLXModel ModelGardenHuggingFacePublisherModel
  RawPredictOnTheEmbeddingModel RawPredictOnTheGenerationModel
  SpeechAdaptationBoost SpeechAdaptationResources SpeechBatchRecognize SpeechDiarization2131
  SpeechBatchRecognizeModels
  SpeechDiarization2131PerChannelAndBatch SpeechDiarization2131V1
  SpeechRecognitionFeatures1799 SpeechRecognitionFeatures1799Languages
  SpeechRecognitionFeatures1799AMR SpeechRecognitionFeatures1799Denoise
  SpeechRecognizers SpeechStreamingRecognize SpeechV1
  SpeechV1AdaptationResources
  StreamGenerateContentThroughTheOfficialSDK
  StreamGenerateContentThroughThePredictionClient
  StreamingPredictOnTheEmbeddingModel StreamingPredictOnTheGenerationModel
  V1Beta1PredictionClientServesWhatV1Serves"
COMPAT_LOCALAI_TESTS="^Test($(echo "$COMPAT_LOCALAI_TEST_NAMES" | tr -s ' \n' '||' | sed 's/^|//; s/|$//'))\$"
# A thirteenth, localaispeech, is the localai shard's instance again for
# the local AI tests that transcribe with whisper.cpp
# (COMPAT_LOCALAI_SPEECH_TESTS: Speech-to-Text's and BigQuery's
# ML.TRANSCRIBE), which the localai shard skips: the localai suite took
# 6,765 s of its 120m in main run 45047408927, 3,360 s of them these
# tests', before Landing 167's six new local AI tests (#1799, #2127,
# #2131), which had run in no shard.
# A fourteenth, gkeupgrade, is the served shard's instance again for
# Kubernetes Engine's upgrade, rollback and rotation tests
# (COMPAT_GKE_UPGRADE_TESTS), which the gke shard skips.
# A fifteenth and sixteenth, computevms and vpcvms, are the served
# shard's instance again for the tests that boot VMs
# (COMPAT_COMPUTE_VM_TESTS, COMPAT_VPC_VM_TESTS), which served skips.
COMPAT_LOCALAI_SPEECH_TESTS="^Test($(echo "$COMPAT_LOCALAI_TEST_NAMES" | tr -s ' ' '\n' | grep -E '^(Speech|BigQueryMLTranscribe)' | paste -sd'|' -))\$"

# The Kubernetes Engine API's tests (COMPAT_GKE_TESTS), which make kind
# clusters beside the instance's: the gke shard, the served shard's
# instance again, runs them, and the served shard skips them. The served
# suite passed its 60m in main runs 45023269046 and 45047408927 (no test
# hung: TestTerraformKMS had run 23 s and TestKMSDiagnoseCarriesNoKeyMaterial
# 3 s), the Kubernetes Engine tests 2,440 s and then 2,828 s of it.
# TestTerraformContainerAsset2395 (#2395): Cloud Asset Inventory's view of
# a cluster's Kubernetes objects, through Terraform.
COMPAT_GKE_TESTS='^Test(GKE[A-Za-z0-9_]*|GcloudContainer[A-Za-z0-9_]*|TerraformContainer(ClusterAndNodePool|PrivateCluster2365|AuthorizedNetworks2365|Asset2395|LoadBalancerService2365|MixedProtocolService2365|CloudDNS2350|CloudDNSClusterScope2350|DualStackService2481|MaxPodsPerNode2575|AdditionalPodRanges2665))$'

# The gkeupgrade shard's tests (COMPAT_GKE_UPGRADE_TESTS), by name, which
# the gke shard skips: Kubernetes Engine's upgrades, rollbacks and
# rotations, through the client and gcloud, each of which moves a
# cluster's control plane or nodes through versions or certificates. The
# gke shard reached go test's 60m in main run 45382531465 once Landing
# 168 (#2100) added them: its 25 tests had taken 3,558 s when the alarm
# stopped TestGKENodeLabelsAndTaints, and TestGKERollbackSafeUpgrade alone
# 577 s. These took 2,080 s of that, which leaves gke about 1,480 s with
# its three tests that never ran (about 30 minutes in all).
COMPAT_GKE_UPGRADE_TEST_NAMES="GKERollbackSafeUpgrade GKERollbackSafeUpgradeComplete GKEUpgradeMasterThenNodePool
  GKERollbackSafeUpgradeRollback
  GcloudContainerClustersUpgrade GKERotationLocationsAndUpgradeInfo
  GcloudContainerRotationLocationsAndUpgradeInfo GKERollbackNodePoolUpgrade
  GcloudContainerNodePoolsRollback GKEAutoUpgradePausesPastItsWindow
  GKEBlueGreenCompleteNodePoolUpgrade GcloudContainerNodePoolsCompleteUpgrade"
COMPAT_GKE_UPGRADE_TESTS="^Test($(echo "$COMPAT_GKE_UPGRADE_TEST_NAMES" | tr -s ' \n' '||' | sed 's/^|//; s/|$//'))\$"

# The computevms and vpcvms shards' tests (COMPAT_COMPUTE_VM_TESTS and
# COMPAT_VPC_VM_TESTS), by name, which the served shard skips: the tests
# that boot Compute Engine VMs, each for minutes. The served shard reached
# go test's 60m in main run 45422957668 once Landing 168 (#2139, #2140,
# #2177, #2179) gave every VM its own metadata server, vTPM and VPC data
# plane: its tests had run 3,592 s when the alarm stopped
# TestShieldedVMHTTPSMetadataServer2179, with 430 tests never run, and
# TestComputeVMsThroughTheGoClient took 345 s (68 s in 45341873552).
# computevms has Compute Engine's VMs, disks, groups and metadata servers
# (1,888 s of that run, plus three tests that never ran), vpcvms the VPC
# networking tests that carry VM traffic (766 s, plus seven that never
# ran), and served keeps about 940 s with the rest of its tests. Landing
# 169's disk tests that boot VMs (#2206: encryption and instance policies,
# Hyperdisk Balanced HA, the volume's ciphertext and regional disks' HA,
# 986 s in all) took served's suite from about 2,560 s to 3,840 s, and its
# job past its 90m with the browser step (run 45680873104): they run here.
# vpcvms has Cloud NAT's VM traffic tests too (#2245), whose echo target
# runs in the VM image their own VM builds, and Shared VPC's, which make
# their host and service projects through Resource Manager, which only
# vpcvms of the served instance's shards exports. VM access scopes
# (TestVMAccessScopesLimitTokens2179) need IAM enforcement: the iam shard.
# IAP's attribute propagation from a workforce sign-in (#2298, under a
# minute, no VM) makes its workforce pool through Resource Manager too.
# Firewall policies (#2359) make their folders, projects and secure tags
# through Resource Manager too, and two VMs whose guests enforce them.
# Cloud VPN's HA and Classic tests (#2383) boot a VM on each of two
# networks and carry their traffic through the tunnels' endpoints.
# Round 2's (#2383) carry a VM's traffic and Cloud DNS's queries through
# IPsec tunnels to an on-premises site, a router container and hosts on
# a Docker network of the instance's. Round 3's (#2383) carry them over
# Cloud Interconnect VLAN attachments to such a site.
# A VM guest's curl of storage.googleapis.com by name through the shared
# Google API relay (#2689) boots a VM too.
# Cloud Workstations (#3374) run here too (computevms 12 to 14 parts for
# their 1,080 s of estimates): its workstations are pods of
# the machine type's vCPUs and memory with Google's 9 GB Code OSS image,
# on the instance's Compute Engine networks, with gcloud and Terraform.
COMPAT_COMPUTE_VM_TEST_NAMES="WorkstationsResources WorkstationsRuntime WorkstationsStartWithoutCapacity
  GcloudWorkstations TerraformWorkstations WorkstationTokenNeedsCredential
  ComputeRegionalDisksThroughTheGoClient ComputeVMsThroughTheGoClient
  ComputeLabelsSchedulingAndExternalIPsThroughTheGoClient ComputeRollingUpdatesThroughTheGoClient2139
  TerraformComputeInstance ComputeRegionalGroupsThroughTheGoClient GcloudComputeInstances
  ComputeOpsAgentWritesLogsAndMetrics ComputeAutoscalerScalesOnRealCPU
  ShieldedVMHTTPSMetadataServer2179 VMMetadataServerFromInsideTheVM2177
  ComputeDiskCMEKSealedAndKeyStateThroughTheGoClient ComputeDiskCSEKStartWithEncryptionKeyThroughTheGoClient
  ComputeDiskAsyncReplicationThroughTheGoClient ComputePlacementPoliciesThroughTheGoClient
  ComputeInstanceScheduleStartsTheVMThroughTheGoClient ComputeHyperdiskBalancedHAThroughTheGoClient
  ComputeDiskVolumeIsCiphertextWhileTheVMWrites ComputeRegionalDisksHAThroughTheGoClient
  ComputeConcurrentVMBootsAnswerSSH2250 ComputeCryptReleasesLoops2536
  ComputeVMResourcesSurface2623 ComputeManagedGroupsSurface2623
  ComputeReopenRestartSetup2572 ComputeReopenAcrossRestart2572
  ComputeTunnelsRestartSetup2679 ComputeTunnelsAcrossRestart2679
  ComputeVMGuestCurlsGoogleAPIsByName2689"
COMPAT_COMPUTE_VM_TESTS="^Test($(echo "$COMPAT_COMPUTE_VM_TEST_NAMES" | tr -s ' \n' '||' | sed 's/^|//; s/|$//'))\$"
COMPAT_VPC_VM_TEST_NAMES="CloudRouterBGPWithARouterApplianceVM2140 ComputeVMNetworkingThroughTheGoClient
  RelayedConnectionsFollowTheEgressFirewall ComputeIPv6ThroughTheGoClient
  CloudNATGivesVMsWithoutExternalIPsEgress GcloudStartIAPTunnel
  RegionalAndInternalIPv6ForwardingRules2140 IPv6OnlyVMsAndGlobalIPv6LoadBalancing2140
  InternalLBAndPSCEndpointCarryVMTraffic2140 VMIdentityThroughALoadBalancerAndSecureWebProxy
  CloudNATTranslatesVMTraffic2140 CloudNATEndpointIndependentMappingAndDynamicPorts2140
  SharedVPCThroughTheGoClient2140 SharedVPCIndividualSubnetsThroughTheGoClient2140
  IAPAttributePropagationThroughTheGoClient IAPWorkforceOIDCSignInThroughTheGoClient CloudDNSPrivateZonesFromVMs2350
  FirewallPoliciesThroughTheGoClient2359 FirewallPoliciesEnforcedOnVMs2359 GcloudFirewallPolicies2359
  TerraformFirewallPolicies2359
  HAVPNToAnOnPremSiteThroughTheGoClient2383 CloudDNSOverVPNToAnOnPremSite2383
  GcloudHAVPNToAnOnPremSite2383 TerraformHAVPNToAnOnPremSite2383
  InterconnectToAnOnPremSiteThroughTheGoClient2383 GcloudInterconnectToAnOnPremSite2383 TerraformInterconnectToAnOnPremSite2383
  InterconnectAttachmentMTUsThroughTheGoClient2423
  HAVPNOverInterconnectThroughTheGoClient2419 GcloudHAVPNOverInterconnect2419
  HAVPNOverPartnerInterconnectThroughTheGoClient2451 TerraformHAVPNOverInterconnect2451
  CloudDNSRound2FromVMs2350 CloudDNSRound3FromVMs2350 InternalLBRegisteredInServiceDirectoryFromAVM2357
  CloudDNSRound4FromVMs2350 CloudDNSRound5FromVMs2350 GcloudDNSRound5 TerraformDNSCrossProject2350
  FirewallPolicyRuleFieldsThroughTheGoClient2359 FirewallPolicyContextsTagsLogsAndLBOnVMs2359
  FirewallPolicyFQDNObjectsOnVMs2561
  HAVPNCarriesVMTrafficThroughTheGoClient2383 ClassicVPNThroughTheGoClient2383
  NCCTrafficAcrossSpokes2400 NCCHybridSpokeOverHAVPN2400 NCCPolicyBasedRouteThroughBackends2400
  NCCPolicyBasedRouteFromAVLANAttachment2425 NCCPolicyBasedRoutesHashPerRoute2425
  ServiceNetworkingProducerDNSZoneFromVM2502 ExternalIPv6SubnetHalves2557 PacketMirroringToACollectorVM2562
  PacketMirroringGKENodes2562 MultiNICPacketMirroring2838"
COMPAT_VPC_VM_TESTS="^Test($(echo "$COMPAT_VPC_VM_TEST_NAMES" | tr -s ' \n' '||' | sed 's/^|//; s/|$//'))\$"

# The nightly spark shard's tests (COMPAT_SPARK_TESTS): BigQuery's Spark
# procedures and the Dataproc API's, which run spark-submit in the pinned
# apache/spark images, so in nightly-sql-ephemeral.yml's spark job, not in
# ci.yml's compat job. That job fails unless every one of them passed, and
# ci.yml's compat-coverage leaves them to it by this pattern rather than by
# name (#2245), so a new Dataproc test is checked there the night it lands.
# With Terraform's Dataproc tests (#1578), and Workbench's JupyterLab
# plugins with Dataproc served (#2198), whose success path only this
# instance gives.
COMPAT_SPARK_TESTS='^Test(BigQuerySpark|BqSpark|Dataproc|GcloudDataproc|TerraformDataproc|WorkbenchJupyterLabBearerAndIdentity$)'
# And the nightly dataflow shard's (COMPAT_DATAFLOW_TESTS), the same
# instance for the Dataflow tests (#2215) in nightly-sql-ephemeral.yml's
# dataflow job, which fails the same way unless every one of them passed.
COMPAT_DATAFLOW_TESTS='^Test(PythonDataflow|JavaDataflow|GoDataflow|DataflowJobsAPI|DataflowSnapshots|DataflowProvided|GcloudDataflow|TerraformDataflow)'
# Its tests that launch Google-provided templates, the Maven builds of
# Google's DataflowTemplates that the instance otherwise makes on a
# template's first launch (Dataflow's provided templates, and gcloud
# dataflow yaml run's Yaml_Template): the dataflow parts that run one are
# given the builds nightly-sql-ephemeral.yml's dataflow-templates jobs
# made (#2276).
COMPAT_DATAFLOW_TEMPLATE_TESTS='^Test(DataflowProvided|GcloudDataflowYAMLRun)'
# The spark shard's tests (compat and browser) whose clusters have the
# RANGER component, which runs the Admin image the instance builds on its
# first use: the spark parts that run one are given the image
# nightly-sql-ephemeral.yml's ranger-image job built (#2276; a part that
# was not built it itself and ran out of time in run 46218672887).
# test/repo holds it to the tests that name the component.
COMPAT_RANGER_TESTS='^(TestDataprocRangerComponent(Admin|Hive|YARN|HDFS)|TestDataprocRangerThroughThePage|TestDataprocYARNHighAvailability)$'
# Both nightly patterns, which compat-coverage leaves to those jobs.
COMPAT_NIGHTLY_TESTS="$COMPAT_SPARK_TESTS|$COMPAT_DATAFLOW_TESTS"

# The shards, in the order ci.yml's matrix lists them.
COMPAT_SHARDS="storage served gke gkeupgrade computevms vpcvms run crossservice scale emulators memorystore sql sqlreplicas alloydb alloydbmetrics acceptance iam localai localaispeech alloydbai bqforecast mgtimesfm mgtimesfm1 managedkafka remotehosts"

# The parts each shard's tests are split over in ci.yml, one job a part
# (docs/ci.md, "No job over 15 minutes"): every job of the run is held to
# 15 minutes, setup included, since a 90-minute crossservice job reached its
# limit and its re-run began again from nothing (main run 46104074032).
# Each part brings up the shard's instance (the same services, fixtures and
# variables), runs its share of the shard's compat and browser tests, and
# the first part also the shard's checks that are not tests (the restart
# probes, the Python and Node.js suites, the logs check): compat_part_items
# picks the share. A part's job is its tests' seconds in
# scripts/compat-durations.tsv plus the shard's setup, the instance's start
# and the browser step's restart: 2.5 to 6.5 minutes, the most in the
# browser-heavy run and crossservice shards (run 46208758112, the first run
# in parts). Each count is the least that keeps the fullest part's tests
# plus its shard's setup within about 10 minutes, or the shard's longest
# single test where that alone is more (gkeupgrade, scale, crossservice,
# emulators, run, localaispeech, remotehosts); a shard whose parts outgrow
# that gets more. Run 46314075305 had eight jobs at 12.5 to 13.4 minutes,
# too close to 15 for a slower runner: gke went from 7 parts to 9,
# gkeupgrade from 5 to 6, sqlreplicas from 8 to 10, run from 17 to 20,
# crossservice from 18 to 21 and emulators from 11 to 13 (their fullest
# part is one long test, but their other parts had reached 12.5 to 13.1
# minutes), with every test's weight refreshed from that run.
# Landing 173's shards: alloydbmetrics (four tests, about 860 s on a
# runner by their estimates) and alloydbai (four, about 1290 s) in three
# parts each, at most 485 s of tests a part; bqforecast, mgtimesfm and
# mgtimesfm1 in one each (180 to 320 s). vpcvms from 4 parts to 5: #1868's,
# #2298's and #2301's IAP tests took its parts from 507 s of tests to 517.
# alloydb went from 4 parts to 6 with #2310: its per-version extensions
# tests (#2302, #2310) add about 1200 s, and each part loads AlloyDB's
# server images (the alloydb-images job's) before its instance starts.
# Then to 10 with #2311: its five TestAlloyDBExtensions2311Postgres tests
# (360 s each by their estimates) add about 1800 s, and 10 parts plan 458
# to 474 s of tests each, about 8 minutes (9 parts planned up to 524 s);
# with #2313's CMEK tests, 481 to 493 s.
# served from 13 parts to 15: #2319's three MIG abandonInstances tests
# (about 290 s by their estimates) took its parts from 500 s of tests to
# 522, and #2321's TestBackupDRFilestoreCMEKVault (160) adds more; 14
# parts planned up to 497 s, 15 plan at most 463 s.
# storage from 11 parts to 13: Landing 173's storage 5/11 (run
# 46522003107) ran out of its 12 minutes in TestStorageObjectVersionsThroughTheBrowser
# with no test hung: its instance took 4 minutes to start, its compat
# tests 195 s, and its browser tests, planned at 188 s, took 251 s with
# five not yet run (newer browser tests had no time, others ran 1.5 to 2.4
# times theirs). With the storage rows refreshed from that run (each
# test's larger time), 11 parts plan 434 s of tests each, 12 plan 397 and
# 13 plan 367.
# gke from 9 parts to 12: main run 46636109120's gke 4/9 reached the job's
# 15 minutes on a slow runner (its instance took 3.6 minutes to start,
# compat.test's setup 3.7 and its tests 1.7 to 2.8 times theirs; the other
# gke parts, and gke 4/9 in four other runs, took 4 to 8 minutes, its two
# tests 76 to 104 s each). Nine parts planned 316 to 401 s of tests, two or
# three tests each; twelve plan at most 299 s, TestGKEClusterSettings alone,
# and no more than two tests a part, so a part is about 7 minutes on an
# ordinary runner (1.5 before its first test) and leaves about 8 for a
# slower one. compat.test now times its setup and charges it to -timeout,
# so a part that still runs long fails with its stacks before the 15.
# #2261's replication tests: alloydbmetrics from 3 parts to 4
# (TestAlloyDBReplicationMetrics2261, 340 s, took its fullest part to
# 460 s of tests; 4 plan at most 375 s, its autoscaling test alone), and
# sql from 14 to 15 (TestAlloyDBReplicationStatusThroughThePage2261,
# 330 s, took its parts from about 432 s to 458; 15 plan at most 427 s).
# #2353's advanced query insights: alloydb from 10 parts to 11
# (TestTerraformAlloyDBObservability2353, 120 s, and TestGcloudAlloyDB's
# observability flags took its parts from 493 s of tests to 516; 11 plan
# at most 466 s); alloydbmetrics from 4 to 5
# (TestAlloyDBAdvancedQueryInsights2353, 400 s, took its parts to 460 s;
# 5 plan at most 400 s); sql stays at 15
# (TestAlloyDBAdvancedInsightsThroughThePage2353, 90 s: at most 434 s).
# #2353 round 2 and #2354 round 2: alloydbmetrics stays at 5 parts with
# TestAlloyDBTrackClientAddress2353 (300 s) and the query forwarding
# test's IAM user through the pooler (120 s to 140 s): at most 460 s a
# part.
# #2354's transparent query forwarding: alloydbmetrics stays at 5 parts
# (TestAlloyDBQueryForwarding2354, 120 s, joins the lightest: at most
# 400 s, the autoscaling test alone) and sql at 15
# (TestAlloyDBQueryForwardingThroughThePage2354, 160 s: at most 445 s).
# sqlreplicas from 10 parts to 12 (#1524 round 2, 2026-12-01): six more
# tests (connector enforcement with a VM, REGIONAL read replicas and their
# failover, a REGIONAL primary's switchover, cross-project replicas, gcloud's
# and Terraform's REGIONAL replica), about 835 s by compat-durations.tsv's
# estimates (twice a Mac's time), would raise the parts' average from 370 s
# of tests to 454; twelve keep it at about 378, as before.
# Cloud DNS (#2350): vpcvms from 4 parts to 5 with round 2's VM test and
# the policy tabs' WCAG time; round 3's VM and browser tests (about 115 s
# measured) leave it at 5, and its client, gcloud and Terraform tests
# (about 75 s) fit served's parts; its Cloud Run job test is
# crossservice's and its pod test gke's, within their parts. Round 4's VM
# test (TestCloudDNSRound4FromVMs2350, 70 s locally, given 150 as round
# 2's) took vpcvms's parts from about 674 s of tests to 704: vpcvms from
# 5 parts to 6 (at most 587 s); its Certificate Manager test joins served's
# parts and its connector subtests sqlreplicas's, within them.
# The nightly shards (#2276), nightly-sql-ephemeral.yml's, held to the
# same 15 minutes: its sql, sqlreplicas and alloydb jobs split each shard
# as ci.yml does (COMPAT_SHARD_PARTS, on an ephemeral instance), and the
# spark and dataflow shards, which are no COMPAT_SHARDS entry, into the
# parts COMPAT_NIGHTLY_SHARD_PARTS gives (their single jobs took 141 and
# over 120 minutes, the dataflow one past its go test deadline, in nightly
# run 46162008268). The counts come from scripts/compat-durations.tsv's
# spark and dataflow rows (nightly runs 46162008268, 46038209387 and
# 45737772345, each test's longest time), whose Maven and image builds the
# nightly now does once, in jobs of their own, and caches. A part spends
# about 3.5 minutes before its tests (the Spark images, the instance's
# start, kind) and its tests stop 13 minutes after they are chosen, so
# the counts leave a part about 5.5 (spark) and 6.5 (dataflow) minutes of
# tests: 20 and 16 parts' 7 and 8.5 ran past that deadline in run
# 46214741398. Dataflow went to 21 parts with #2256's Firestore to
# Firestore and hidden-template tests (580 s more), which keep its parts'
# average near 500 s, and to 23 with #2256 round 4's Elasticsearch, hidden
# Kafka, Pub/Sub CDC and (default) Firestore tests (920 s more: 11,493 s
# in 23 parts is 500 s each, the longest part the 555 s of
# TestDataflowProvidedSpannerToGCSText alone), and to 26 with #2266's
# rounds 2 and 3 (VPC servers, Kafka, Redis sinks, MongoDB and ClickHouse
# templates: 12,711 s in 26 parts is 489 s each), and to 29 with #2266
# round 4's migration, HBase, Managed I/O, secure Kafka and Redis TLS
# tests (1,359 s more: 14,070 s in 29 parts is 485 s each). And to 40
# (#2256), so that a dataflow part is about 10 minutes, within its 12-minute
# budget (scripts/ci-job-budgets.tsv): 14,330 s in 40 parts is 358 s each,
# and a part spends 3.5 to 5.5 minutes before its tests (2 of them taking
# the templates' builds), so 29 parts' 494 s came to 11.7 to 13.7 minutes.
# Landing 179 (2026-12-02), by compat_part_items over compat-durations.tsv:
# vpcvms from 5 parts to 6, Cloud DNS round 2's VM test (#2350) beside
# #2359's firewall policy tests taking its parts to 613 s of tests at 5
# (511 s at 6; at 7 the first part's three pinned items alone are 490 s);
# sql from 15 to 16, #1524 rounds 2 and 3's connector enforcement, IAM
# group, cross-project restore and Backup and DR tests (384 s) taking its
# parts to 492 s at 15 (461 s at 16).
# spark from 26 parts to 30 (2026-12-02): nightly run 46804332705's spark 11/26
# and 21/26 ran out of their 13 minutes in the browser step, each a compat
# test of 5 minutes and a browser test the durations file had at 26 and 134 s
# that took 139 and 170. With the spark rows at their longest passing times
# (10,969 s), a part with both kinds pays about 75 s more to start the
# instance again and Chrome for its browser step; at 26 parts such a part
# plans up to 522 s with that, past the about 420 s left after a slow
# runner's 4.7 minutes of pulls, start and tools setup (spark 11/26). At 30
# none plans over 428 s; the compat-only parts are one test each over 420 s
# (TestDataprocClusters 601, TestDataprocHDFS 551, TestDataprocYARNHighAvailability 485).
# Landing 180 (2026-12-02): #2365 round 2's GKE firewall, gcloud and
# Terraform private cluster tests (520 s by their estimates) take gke's 12
# parts to at most 386 s of tests, well inside 15 minutes; gke stays at 12.
# #2365 round 3 (2026-12-02, the same Landing 180, stacked): the control
# plane, Autopilot, dual-stack, gcloud and Terraform authorized networks
# tests (900 s by their estimates) take gke's 12 parts to about 460 s of
# tests each, still well inside 15 minutes; gke stays at 12.
# #2317 round 4 (2026-12-02): alloydb stays at 11 parts
# (TestAlloyDBExtensionsPostgres17 and 18 at 440 s, 14 to 16 at 280: at
# most 582 s of tests, from 570) and sql at 16
# (TestAlloyDBVectorSearchThroughThePage2317, 70 s: at most 466 s).
# TestDataprocClusters, split in five (#2276), is now four tests of 170 to
# 260 s (compat-durations.tsv's estimates) and one under 2 s.
# Landing 180 (2026-12-02), by compat_part_items over compat-durations.tsv
# after all its merges, each shard given the fewest parts that plan at most
# about 480 s of tests a part (the largest part's planned seconds; 15
# minutes leaves about 7 for an instance's start, pulls and Chrome):
# vpcvms from 6 parts to 8 (Cloud DNS rounds 3 to 5 and Service Directory
# round 3 beside #2359's firewall policy tests: 633 s at 6, 543 at 7, 490
# at 8, the first part's pinned setup and probe tests, which more parts do
# not lower); alloydb from 11 to 14 (#2317 and #2311 round 4: 582, 537,
# 498, 464; main run 46863935392's alloydb 10/11 ran out of its deadline
# with TestAlloyDBConnectorsSendRealSQL at 195 s, now 210, and 14 parts
# still plan 440 to 464 s each); managedkafka from 4 to 7 (#2358 rounds 3 and 4 and #2366: 795,
# 635, 530, 460); served from 15 to 18 (this landing's GKE, Cloud DNS,
# Service Directory and Certificate Manager tests: 574, 539, 508, 479);
# sql from 16 to 17 (481, 453) and sqlreplicas from 12 to 13 (506, 471).
# Three shards are at a single test that no part count splits:
# gkeupgrade 600 s, emulators 493 s and localaispeech 513 s; their counts
# stay. The rest plan at most 468 s a part.
# #2296 (2026-12-02): TestDataprocYARNHighAvailability is two tests, the
# RANGER one (rmadmin, the plugins, a failover, the deny policy) 300 and
# TestDataprocYARNHighAvailabilityJobs (a job across the failover) 195,
# their 248 s and 160 s on an M-series Mac times 1.2 (the one test's 485 s
# in CI to its 402 s on that Mac); TestDataprocHAJobDrivers is 345 (285 s),
# and the #2296/#2351 tests that had no row TestDataprocHDFSHAStoppedMasters
# 295 (246 s), TestDataprocSecondaryWorkerNames 135 (111 s) and
# TestDataprocStoppedNodeKeepsAddress 120 (98 s). With land/180's spark
# rows and fix/2254-ephemeral-nightly-next's TestDataprocHDFS split, the 30
# parts' spark rows add to 12,277 s and none plans over 444 s (463 at 29).
# spark from 30 parts to 31 (2026-12-12, PR #2553's rework): branch nightly
# run 47583681463's spark rows (compat-durations.tsv, 18 raised to their
# passing times there, TestDataprocOnGKE and TestDataprocOnGKEThroughThePage
# at 300, TestDataprocHDFSHAStoppedMasters at 450, estimates) plan up to
# 486 s at 30 parts and 470 s at 31.
# served from 15 parts to 18 (2026-12-02, #2319): main's 15 parts already
# planned up to 549 s of tests by compat-durations.tsv, and #2319's MIG
# target pool tests (Go client, gcloud, Terraform and browser, 185 s by
# their estimates) take them to 561 s; 17 parts plan up to 496 s, 18 at
# most 468 s.
# served from 18 parts to 19 (2026-12-02, #2319): the MIG all-instances
# configuration, instance flexibility and target size policy tests (Go
# client, gcloud, Terraform and browser, 210 s by their estimates) take 18
# parts to 480 s; 19 plan at most 455 s.
# alloydb from 11 parts to 16 (2026-12-02): main CI 46863935392's alloydb
# 1, 7 and 10 of 11 ran out of their test time. The alloydb rows, raised to
# the longest times of that run and 46831933133, add to 6,730 s, 612 s a
# part at 11; at 16 none plans over 441 s.
# vpcvms from 6 parts to 7 (#2359's second round, 2026-12-02): its three
# VMs, two peered networks and internal load balancer test (286 s carried)
# took the parts to 564 s at 6; at 7 none plans over 490 s (the first's pins).
# served 15 to 17, computevms 7 to 8, sql 16 to 17 and sqlreplicas 12 to 13
# (2026-12-02): main CI 46951818774's served 5/15 ran out of its test time
# with TestComputeMIGRepairs2220 (192 s) unplanned, one of 334 tests the
# durations file had no row for. The rows are now the longest times of that
# run, 46893405408 and 46863935392 (kept where the file had more), and
# these counts keep every one of those shards' parts under about 470 s.
# Landing 180 after #2385 (2026-12-02), main merged in: each alloydb row
# keeps the higher of the two estimates (#2385's measured times, this
# landing's #2317 and #2311 round 4 rows and TestAlloyDBConnectorsSendRealSQL
# at 210 s), and alloydb keeps #2385's 16 parts, which plan 418 to 447 s
# each (17 would only lower the largest to 440). The other shards' counts
# above are unchanged.
# Landing 180 with main's v0.12.0, #2394 and #2398 merged in (2026-12-02):
# each shard takes the larger count of the two sides (served 18, vpcvms 8,
# managedkafka 7 from the landing; computevms 8, sql 17, sqlreplicas 13 from
# main) over the union of both durations files (each row's larger time).
# compat_part_items then plans served at 518 s at 18 (490 at 19), so 20
# (466); localaispeech at 503 s at 10 (main's TestSpeechRecognitionFeatures1799
# rows), so 11 (446); and remotehosts 6, not 5, so the stand-in step gets a
# part of its own and no compat test rides beside a 575 s walk-through
# (largest multi-test part 21 s). The others' largest parts with more than one
# test: storage 392, gke 454, gkeupgrade 463, computevms 460, vpcvms 477,
# run 420, crossservice 429, scale 477, memorystore 477, sql 481,
# sqlreplicas 477, alloydb 471, alloydbmetrics 345, iam 378, localai 427,
# alloydbai 465, managedkafka 475; emulators (493), gkeupgrade (600),
# localaispeech (513) and remotehosts (700) top out at a single test.
# iam from 2 parts to 3 (#2393): its alone step (240 s, two single-service
# instances) takes a part of its own, and the suite's 642 s of tests stay
# split in two (about 330 s a part).
# scale from 7 parts to 8 (#2387, 2026-12-02): TestPythonGCPCBatchPredictionLabels
# (150 s by its estimate: 45 s on a Mac with its images built, twice that on
# a runner, plus building the model server and GCPC fixtures) took its
# fullest part from 468 s of tests to 489; 8 plan at most 452 s.
# #2396 (2026-12-02): the dataflow shard's largest part planned 555 s,
# TestDataflowProvidedSpannerToGCSText alone, whose row was its share of the
# old TestDataflowProvidedTemplatesMore (#2274's split) from nightly runs
# that built DataflowTemplates' v1 module in the test. The nightly now gives
# its parts the modules' builds (#2276): with v1 prebuilt the test took
# 110 s on a loaded Mac, so its row is 240 (about twice that, for CI's
# runners). With TestDataflowProvidedKafkaToSpannerYaml (300: 185 s on the
# Mac, its pipeline-yaml launcher's image built in it) the dataflow shard's
# 40 parts plan at most 480 s each (TestGcloudDataflowYAMLRun and
# TestGcloudDataflowYAMLRunJavaProvider, 480 s each, alone in their parts).
# #2256 round 5 (2026-12-02): its 17 tests of the classic and yaml
# templates added (2,560 s planned, each row about twice its time on a
# loaded Mac) would put 40 parts at 479 s; at 42 the two 480 s tests stay
# alone in their parts and every other part plans at most 460 s.
# #2261's fourth round (2026-12-02): alloydbmetrics from 5 parts to 6
# (TestAlloyDBPoolMetrics2261, 360 s, 176 s on an M-series Mac, took its
# fullest part to 480 s of tests; 6 plan at most 400 s,
# TestAlloyDBAdvancedQueryInsights2353 alone); sql stays at 16
# (TestAlloyDBPoolMetricsThroughThePage2261, 120 s: at most 470 s).
# #2386 (2026-12-02): alloydbmetrics from 6 parts to 7
# (TestAlloyDBPoolerStatsConsole2386, 380 s, 191 s on an M-series Mac,
# would take its fullest part to 480 s; 7 plan at most 400 s,
# TestAlloyDBAdvancedQueryInsights2353 alone); sql stays at 16
# (TestAlloyDBPoolerStatsUsersThroughThePage2386, 60 s: at most 473 s).
# alloydb from 16 parts to 20 (#2257 round 7, 2026-12-02): main CI run
# 46951818774's alloydb 11/16 timed out TestDataMigrationPostgresCloudSQLSelectedDatabases
# in its CDC wait. The test was not racy: its part planned about 440 s of
# tests, but the AlloyDB image loads and the instance's start left that
# runner 6m0s of -timeout, TestAlloyDBExtensionsPostgres16 (224 s) and
# TestDataMigrationMySQLDumpPath (68 s) ran first, and the test had about
# 40 s. The 16 parts' runners left 5m27 to 9m49 after setup and ran 156
# to 384 s of tests (about 0.87 of their plans). At 20 every part of
# several tests plans at most 360 s (about 313 s run, under the slowest
# runner's 327); the two 440 s extension tests keep a part each, as at 16.
# sql from 16 parts to 17 and sqlreplicas from 12 to 13 (#1524 round 4,
# 2026-12-02): TestBackupDRRestoreEncryptionKeys1524 (276 s) and its page
# test (88) took sql's parts to 484 s, TestCloudSQLExternalReplicaRegionalByPatch1524
# (350) sqlreplicas' to 509; at 17 and 13 none plans over 456 and 477 s.
# sqlreplicas from 13 parts to 15 (#2348, 2026-12-02): the Java, Python and
# Node.js connectors' PSC tests (330 s each, with the connectors' image
# built in their part) and the auto-connection statuses (60) add 720 s;
# 13 parts plan up to 522 s, 14 up to 490, 15 plan 440 to 456 s each.
# served from 15 parts to 19 (#1578 round 8, 2026-12-02): its four Compute
# Engine Terraform tests (551 s) took its parts from 549 s of tests at 15,
# already past the about 480 s a part may hold, to 585 s; at 18 the longest
# plans 488 s, at 19 462 s (compat_part_items over compat-durations.tsv).
# served from 19 parts to 20 (#1578 round 9, 2026-12-02): its five new
# Terraform tests (Compute Engine snapshots, templates and target
# instances, service attachments, Shared VPC and resource IAM, and Cloud
# Monitoring services, SLOs and snoozes; 499 s) take its longest part to
# 488 s at 19; at 20 it plans 465 s. The run and crossservice shards' new
# Terraform tests leave their longest parts as they were (420 s and 452 s).
# vpcvms from 6 parts to 8 (2026-12-02, #2383): Cloud VPN's HA and Classic
# tests (300 and 150 s, twice their first run's time on a Mac with the GoBGP
# image to build) and its two browser tests took its parts to 596 s at 6
# and 510 at 7; at 8 they plan 441 s, and the first 490 for its one pinned
# item. served's VPN gcloud and Terraform tests add 6 s to its parts.
# vpcvms from 8 parts to 10 (2026-12-02, #2383 round 2): Cloud VPN's four
# on-premises site tests (230, 280, 80 and 85 s) and its sites' browser
# test (30) took its parts to 584 s at 8 and 520 at 9; at 10 none plans
# over 467 s.
# vpcvms from 10 parts to 11 (2026-12-02, #2383 round 3): Cloud Interconnect's
# three on-premises site tests (320, 60 and 60 s) and its browser test (60)
# took its parts to 517 s at 10; at 11 none plans over 471 s.
# Merged for #2400 (2026-12-02): each shard keeps the larger count of
# its branches' (#2359 round 2, #2383 rounds 1-3, #2348).
# vpcvms from 11 parts to 13 and served from 18 to 20 (2026-12-02, #2400):
# Network Connectivity Center's VM traffic and hybrid spoke tests (460 and
# 200 s) and its browser tests (30 each) took vpcvms's parts to 518 s at
# 12; at 13 none plans over 478 s. served planned 530 s at 18 after the
# merges (its gcloud and Terraform NCC tests add 100 s); at 20 none plans
# over 477 s.
# managedkafka 7 to 9 (2026-12-02, #2358 round 6): the full-disk, Debezium
# private-IP and schema registry tests add about 540 s, 550 s a part at 7;
# at 9 none plans over 450 s.
# #2365 round 4 (2026-12-02, Landing 181): the LoadBalancer Service, gcloud
# and Terraform tests (535 s by their estimates) take gke's 12 parts to
# about 505 s of tests each; gke goes to 13 to keep them under 480 s.
# #2365 round 5 (2026-12-02, Landing 181, stacked): the UDP, client
# address, mixed-protocol and cross-cluster tests, gcloud and Terraform
# (745 s by their estimates) take gke's 13 parts to at most 500 s of tests
# by compat_part_items; gke goes to 14, at most 479 s.
# #2350 round 6 (2026-12-02, Landing 181): Cloud DNS for GKE's Go client,
# gcloud and Terraform tests (520 s by their estimates) leave gke's 12
# parts at about 475 s of tests at most; its browser test (120 s) and the
# record sets filter test take served from 18 parts to 19 (493 s at 18,
# 468 at 19).
# Landing 181 (2026-12-03), by compat_part_items over compat-durations.tsv
# after all its merges (each shard first at the most parts any of its
# branches gave it, compat-durations.tsv's rows the union of theirs at
# each test's largest time), each shard given the fewest parts whose
# multi-test parts plan at most about 480 s of tests: gke from 14 parts
# to 18 (#2365 rounds 4 and 5 beside #2350 rounds 6 and 7: 605 s at 14,
# 564 at 15, 499 at 16, 481 at 17, 470 at 18); served from 20 to 24 (the
# merged #1578, #2319, #2350, #2357, #2358, #2383 and #2400 tests: 572 s
# at 20, 545, 520, 497, 477 at 24); sql from 17 to 19 (519, 490, 465);
# sqlreplicas from 15 to 16 (495, 458); memorystore from 11 to 12 (484,
# 443). TestCloudAsset2366Packages (#2366 round 6) builds the package
# tools image inside its part, so its row was
# 480 s (360 since Landing 345), its 240 s of test and the build: crossservice's 22 parts give it
# a part of its own (480 s), and the others plan at most 474 s. Four
# shards' longest part is one item that no count splits (gkeupgrade
# 600 s, emulators 493 s, localaispeech 513 s, remotehosts 700 s), as in
# Landing 180; the rest plan at most 478 s a part.
# #2365's three GKE*ThroughTheBrowser2365 tests (355 s), which ran in no
# served part (storage's browser step skipped them), join served's browser
# step: 492 s at 24 parts, served goes to 25, at most 472 s.
# A shard whose instance serves AlloyDB plans at most about 410 s a part
# (PR #2456's run 47228442488, sql 5/19: 470 s planned, and its browser
# test, 270 s, had 218): such a part spends about 212 s before "Check the
# time setup left" (Load AlloyDB's server images alone 86 s), then about
# 125 s on the instance's prefetch and `up` and 48 s on compat.test's tools
# container, which that check does not count, out of the job's 810 s
# (780 since #2620's watchdog). By
# compat_part_items: sql from 19 parts to 22 (470 s, 426 at 21, 407 at
# 22), sqlreplicas from 16 to 18 (458, 413), alloydbmetrics from 7 to 8
# (460, 400). alloydb's and alloydbai's longest parts are one item each
# (440 and 450 s), which no count splits.
# remotehosts' four walk-throughs carry their measured times since main
# runs 47239808392, 47303490173 and 47374693358 (they were estimates, up
# to 700 s): its 6 parts plan at most 451 s, each walk-through and the
# stand-in step still a part of its own.
# vpcvms from 13 parts to 14 (2026-12-03, #2400 round 2): Network
# Connectivity Center's policy-based route VM test (310 s) takes its parts
# to 502 s of tests at 13 by compat_part_items; at 14 none plans over
# 467 s. served keeps 24 (TestNCCLimitsAndQuotas2400 is 5 s).
# #2412 and #2423 (Landing 182, 2026-12-03), by compat_part_items over
# compat-durations.tsv: their three tests (320 s) take vpcvms from 13
# parts to 14 (503 s at 13, 468 at 14).
# vpcvms from 14 parts to 15 (2026-12-03, #2425): the VLAN attachment
# and per-route hash policy-based route VM tests (340 s and 140 s) take
# its parts to 501 s at 14; at 15 none plans over 467 s. served keeps 24
# (478 s; the route quota and internal range tests are 5 s each).
# #2417 (Landing 182, 2026-12-03): TestGKEPodsAndAnOnPremSiteOverHAVPN2417
# (400 s) takes gke from 18 parts to 19 (481 s at 18, 470 at 19);
# TestRunDirectVPCEgressReachesAnOnPremSite2417 (80 s) leaves crossservice's
# 22 parts at most 480 s (the one-item part).
# Landing 182 (#2507, 2026-12-03): TestServiceNetworkingPeeredDNSDomainFromAlloyDB2507
# (180 s, its private AlloyDB cluster) takes sql from 19 parts to 20 (481 s
# at 19).
# #2514 (2026-12-03): TestServiceNetworkingPeeredDNSDomainFromFilestore2514
# (30 s) takes served from 24 parts to 25 (481 s at 24, 462 at 25);
# TestServiceNetworkingPeeredDNSDomainFromCloudSQL2487 now holds its
# negative lookup 60 s (90 s a row), and sql at 20 plans at most 462 s, run
# at 20 at most 439 s.
# #2408 (2026-12-03): the yaml module's Iceberg templates' three tests
# (TestDataflowProvidedMySQLIcebergYaml 280, ...PostgreSQLIcebergYaml 260
# and ...KafkaToIcebergYaml 400, about twice their 138, 129 and 270 s on a
# loaded Mac) put the dataflow shard's fullest part at 481 s at 42 parts;
# at 43 every part plans at most 480 s.
# #2419 (2026-12-03): its two vpcvms tests (180 s) leave vpcvms at 14 parts,
# at most 480 s each (460 at 15).
# #2458, #2452 (Landing 182): TestRedisSecondMaintenanceRelease2458 (229 s)
# and TestMemorystoreSelfServiceApplyThroughThePage2452 (128 s) took
# memorystore's 12 parts to 483-493 s; at 13 they plan at most 455 s.
# #2450 (2026-12-03), by compat_part_items over compat-durations.tsv: its
# two browser tests (140 s) take vpcvms from 14 parts to 15 (490 s at 14,
# 460 at 15, every part at most 480).
# sql from 19 parts to 20 (#2453, 2026-12-03): TestCloudSQLMySQLVector2453
# (150 s; 82 s on a Mac with its image's build) took sql's fullest part from
# 472 s of tests to 483; 20 plan at most 456 s.
# #2451 (2026-12-03), by compat_part_items over compat-durations.tsv: its
# two vpcvms tests (150 s) leave vpcvms at 15 parts (468 s at most, 460 at
# 16).
# #2458 (Valkey maintenance versions): TestValkeyMaintenanceVersions2458
# (256 s) and TestValkeySelfServiceApplyThroughThePage2458 (90 s) keep
# memorystore at 13 parts, each planning at most 472 s (compat_part_items,
# 2026-12-03).
# #2465 (2026-12-03), by compat_part_items over compat-durations.tsv: its
# two browser tests (120 s) leave vpcvms at 15 parts (476 s at most, 460 at
# 16).
# #2457, #2467: TestRedisInstanceTags2457 (66 s) and
# TestValkeyMaintenanceV1Beta2467 (232 s) took memorystore's 13 parts to
# 490-498 s (the first with its 125 s preload); at 14 each plans at most
# 464 s (compat_part_items, 2026-12-03).
# sql from 19 parts to 20 (#2422, 2026-12-03): TestCloudSQLLogsToStorage
# (100) and TestGcloudSQLLogsToStorage (160), measured at up to 85 s and
# 155 s on a Mac, take its largest part to 485 s at 19; at 20 none plans
# over 459 s.
# #2440/#2441 (2026-12-03): their three sql compat tests (84, 120 and
# 54 s by their rows) took sql's 19 parts past 486 s of tests; 20 plan at
# most 466 s each (compat_part_items over compat-durations.tsv).
# #2479/#2480 (2026-12-03): with those rows measured (124 and 58 s) and
# TestCloudSQLCommunicationPageOptIn2480 (b, 20 s), sql's 20 parts plan
# at most 468 s each.
# #2481 (2026-12-03): its gcloud (365 s) and Terraform (230 s) dual-stack
# tests take gke from 18 parts to 20 (499 s at 18, 483 at 19, 474 at 20).
# #2483 (2026-12-03): its cross-cluster IPv6 test (205 s) takes gke from
# 20 parts to 21 (481 s at 20, 469 at 21).
# served from 24 parts to 25 (#2413 and #2424, 2026-12-03, by
# compat_part_items over compat-durations.tsv):
# TestBackupDRRestoreHyperdiskPerf2424 (215 s) took its largest part to
# 486 s; at 25 none plans over 466 s. sql keeps 19 (at most 476 s).
# #2491 (2026-12-03): TestBackupDRRestoreHyperdiskPerf2424 down to 43 s and
# TestBackupDRVMRestoreHyperdiskPerf2491 (133 s) added: served at most 464 s
# a part (part 1 379 s with its 85 s), sql 474 s (part 1 353 s with its 120 s).
# #2485/#2486 (2026-12-03): that test grows to 275 s (node-to-node and
# VM IPv6 traffic); gke stays at 21 parts, at most 470 s (part 1 232 s
# plus its 140 s preload).
# #2492 (2026-12-03): TestGKEServiceSyncEventsAndWarnings2492 (250 s)
# takes gke from 20 parts to 21 (481 s at 20, 470 at 21).
# #2495 (2026-12-03): its node lifecycle test (295 s) keeps gke at 21
# parts, at most 479 s (part 1 239 s plus its 140 s preload).
# sql from 19 parts to 20 (#2494, 2026-12-03, by compat_part_items over
# compat-durations.tsv): gcloud's restores now wait (--no-async), so
# TestBackupDRRestoreHyperdiskPerf2424 takes 82 s and
# TestBackupDRVMRestoreHyperdiskPerf2491 244 s; at 19 sql planned 482 s, at
# 20 at most 459 s. served keeps 25, at most 471 s.
# #2496 (2026-12-03): TestGKEServiceEventAggregationAndSpamFilter2496
# (120 s) keeps gke at 21 parts (at most 474 s a part; 483 at 20).
# 464 s (compat_part_items, 2026-12-03). #2473: TestValkeyV1BetaMethods2473
# (82 s) and TestGcloudBetaMemorystore2473 (72 s) keep memorystore at 14
# parts, each planning at most 474 s, the first with its 125 s preload
# (compat_part_items, 2026-12-03).
# (compat_part_items, 2026-12-03). #2505: TestValkeyPscIPVersion2505
# (152 s) took memorystore's 14 parts to 475-485 s; at 15, with
# TestValkeySelfServiceApplyThroughThePage2458 (90 s) moved here from
# storage, each plans at most 455 s (compat_part_items, 2026-12-03).
# #2516 (2026-12-03): TestGKEServiceStaticIPAndTier2516 (180 s) takes gke
# from 21 parts to 22 (480 s at 21, 470 at 22; each part checked with
# compat_part_items).
# #2499 (2026-12-05): its node auto-repair test (320 s) takes gke from
# 21 parts to 22 (489 s at 21, 479 at 22, part 1 239 s plus its 140 s
# preload).
# sql from 20 parts to 21 (#2520, 2026-12-05): TestCloudSQLMySQLVectorOuterRefs2520
# (67 s) on the mysql-vector stack took sql's fullest part to 482 s of tests; 21 plan at most 459 s.
# Landing 182 (2026-12-05), by compat_part_items over the merged
# compat-durations.tsv and the landing's own test lists: served from 25
# parts to 26 (494 s at 25, 475 at 26), gke 22 to 25 (519, 497 at 23, 489
# at 24, 475 at 25), vpcvms 15 to 17 (534, 501 at 16, 472 at 17),
# crossservice 22 to 23 (484; 480 at 23, its first part's one item), sql 22
# to 25 (526, 502 at 23, 480 at 24, 461 at 25: a margin for its AlloyDB
# setup), managedkafka 9 to 10 (485, 449). Every other part plans at most
# 480 s but the one-item parts no count splits: gkeupgrade 600 s,
# emulators 540 s (TestFirestoreCompactsItsVersionsBeforeTheHeapFills) and
# localaispeech 513 s.
# #2518 (2026-12-05): TestGKEServiceIPv6AddressAndTierChange2518 (110 s)
# keeps gke at 22 parts (470 s at 22; with #2499's 320 s test as well,
# 479 s at 22 and 469 at 23, by compat_part_items).
# #2444 (2026-12-05): TestGKEIPMasqAgentAndPodSecondaryRange2444 (300 s).
# On land/182 with #2518 gke already planned 522 s at 22 parts (476 at 25);
# with #2444 537 at 22, 489 at 25, 475 at 26: gke to 26 parts
# (compat_part_items and compat_part_seconds, each part checked).
# #2513: TestValkeyPscIPv6_2513 (128 s) and TestValkeyPscIPVersion2505,
# now 66 s, keep memorystore at 15 parts, each planning at most 458 s
# (compat_part_items, 2026-12-05).
# #2543: TestValkeyPscEndpointsFromAVM2543 (164 s) keeps memorystore at
# 16 parts, the fullest planning 479 s (470 before it; compat_part_items
# and compat_part_seconds, each part checked, 2026-12-07).
# #2458 (2026-12-13): TestRedisEveryLineMaintenanceRelease2458 (120 s) and
# TestRedisClusterTargetNodeType2458 (62 s) keep memorystore at 16 parts,
# each planning at most 480 s (470 before them; compat_part_items and
# compat_part_seconds, each part checked).
# #2713 (2026-12-13): TestRedisClusterNodeTypeAlone2713 (160 s) takes
# memorystore from 16 parts to 17: with it and #2458's tests on main the
# fullest of 16 planned 500 s (490 without it); of 17, 473 s
# (compat_part_items and compat_part_seconds, each part checked).
# #2746 (2026-12-13): TestRedisClusterDiscoveryEndpointFixed2746 (60 s)
# keeps memorystore at 17 parts, each planning at most 477 s (compat_part_items
# and compat_part_seconds, each part checked).
# #2750 (2026-12-13): TestValkeyNodeTypeReplacesNodes2750 (190 s) takes
# memorystore from 17 parts to 18: with it the fullest of 17 planned 488 s
# (477 without it); of 18, 457 s (compat_part_items and
# compat_part_seconds, each part checked).
# #2751 (2026-12-13): TestMemorystoreNodeTypeLimits2751 (145 s) keeps
# memorystore at 18 parts, each planning at most 466 s (compat_part_items
# and compat_part_seconds, each part checked).
# Landing 183 (2026-12-05), by compat_part_items and compat_part_seconds
# over the merged compat-durations.tsv and the landing's own test lists:
# gke from 25 parts to 26 with #2518 and #2444 (489 s at 25, 475 at 26,
# 465 at 27). Every other part plans at most 480 s but the one-item parts
# no count splits: gkeupgrade 600 s, emulators 540 s, localaispeech 513,
# 496 and 487 s, and nightly spark 601 and 551 s.
# The oversized single tests (fix/ci-oversized-parts, 2026-12-05): each
# test that alone planned over 480 s is split or trimmed
# (scripts/compat-durations.tsv's note), and gkeupgrade goes from 6 parts
# to 7 (at 6 its parts planned up to 509 s once TestGKERollbackSafeUpgrade
# was two tests; at 7 at most 490, TestGKERollbackSafeUpgradeRollback
# alone) and localaispeech from 11 to 12 (509 s at 11, 480 at 12).
# emulators stays at 13 (at most 453 s) and spark at 30 (449).
# Main run 47593152474 (fix/ci-kafka-parts-593, 2026-12-05): with
# managedkafka's rows raised (scripts/compat-durations.tsv's note) it goes
# from 10 parts to 11 (484 s at 10, 450 at 11).
# crossservice, its rows raised to main runs' times, from 23 parts to 25
# (500 s at 23, 480 at 24 with 479 beside the one-item part, 460 at 25).
# Main run 47643502032 (fix/ci-sql-durations-2, 2026-12-06): sql 9 ran out
# of its deadline in the browser block after TestCloudSQLMySQL56,
# TestCloudSQLMySQLVectorOuterRefs2520 and TestCloudSQLCustomerManagedCA ran
# past their rows; with those raised sql goes from 25 parts to 26 (482 s at
# 25, 464 at 26). The same run's 25 sql parts then refreshed 22 more rows
# (each that ran over 15 % and 8 s past its row is planned at 110 % of its
# time, the MySQL vector tests most): sql goes to 28 parts (496 s at 26,
# 478 at 27, 462 at 28).
# #2542 (2026-12-05): TestGKEILBIPv6HoldAndEndpointType2542 (95 s) keeps
# gke at 26 parts (largest part still 475 s; 465 at 27).
# #2557 (2026-12-05): TestExternalIPv6SubnetHalves2557 (225 s, a VM) in
# vpcvms, which already planned 534 s at 15 parts; with it 549 at 15, 515
# at 16, 485 at 17, 460 at 18: vpcvms to 18 parts (compat_part_items and
# compat_part_seconds, each part checked). served plans 494 s at 25 on this
# base, untouched here.
# #2536 (2026-12-05): TestComputeCryptReleasesLoops2536 (240 s, an
# estimate) takes computevms to 483 s at 8 parts: 9 parts, at most 440 s
# (compat_part_items' greedy split over compat-durations.tsv).
# #2550 (2026-12-05): TestCloudSQLLogsEnterprisePlus2550 (110 s),
# TestCloudSQLLogsUpgradeSwitch2550 (150 s) and
# TestCloudSQLUpgradeEditionThroughThePage2550 (30 s) take sql's fullest
# part from 473 s to 484 s at 25 parts: sql to 26, at most 466 s
# (compat_part_items and compat_part_seconds); sqlreplicas, with
# TestCloudSQLLogsSwitchReplicaRefused2550 (60 s), stays at 18 (418 s).
# #2546 (2026-12-05): TestGKEServicesAndPodRanges2546 (100 s) keeps gke
# at 26 parts (475 s, 489 at 25) and TestGKEServedPodAndServiceRanges2546
# (110 s, a browser test) served at 26 (479 s), by compat_part_items
# and compat_part_seconds.
# #2623 part 3 (2026-12-06): TestV1Beta1PredictionClientOnCustomContainers2623
# (50 s) takes scale's fullest part from 477 s to 484 s at 8 parts: scale
# to 9 (compat_part_items and compat_part_seconds, each part checked).
# #2621 (2026-12-06, no job over 12 minutes): with compat-durations.tsv's
# rows raised to the six main runs of 2026-12-06, each part's job was its
# planned seconds plus a shard's overhead (setup, the instance's start and
# stop, the browser step's restart, the uploads) of 90th percentile 44 s
# (vpcvms) to 278 s (alloydbmetrics) over those runs, and more in a first
# part (the restart probes and the suites: up to 534 s in run's). Each
# count is now the least that keeps every part's planned seconds plus its
# shard's 90th-percentile overhead within 11.5 minutes and its tests
# within 480 s, by compat_part_items and compat_part_seconds, each part
# checked: served 26 to 27, gke 26 to 28, gkeupgrade 7 to 8, vpcvms 18 to
# 19, run 20 to 22, crossservice 25 to 27, scale 8 to 9, emulators 13 to
# 14, memorystore 15 to 16, sql 28 to 31, sqlreplicas 18 to 21 (its
# overhead the largest but alloydbmetrics': 413 s a part at most), alloydb
# 20 to 21 and localai 9 to 10, 162 parts in each matrix; and run's,
# emulators', served's and sql's first parts start at more seconds
# (PART1_SECONDS), so they take fewer tests. Two parts still plan past
# 480 s, each one test alone that no count splits:
# gkeupgrade's first (TestGKERollbackSafeUpgradeRollback, 588 s; the job
# 12.4 to 13.1 minutes, allowed 14 in scripts/ci-job-trend-allowances.tsv)
# and remotehosts' TestByocFirstRunWalkThrough (529 s, a part with no
# instance of the shard's: jobs under 11 minutes).
# The control plane upgrade that restarts once (#2621) takes
# TestGKERollbackSafeUpgradeRollback to 240 s (the allowance goes) and four
# more gkeupgrade rows down, so it goes from 8 parts to 6 (at most 358 s;
# 480 at 5). A warm start's fixes (#2621) take remotehosts'
# TestByocFirstRunWalkThrough to 405 s and
# TestByocWalkThroughCarriesAServiceAcrossClouds to 400. The two parts
# gkeupgrade frees go to computevms, 9 to 10 (490 s at 9 with main's rows
# on 2026-12-07, 437 at 10), and served, 27 to 28 (482 s at 27, 465 at
# 28): no compat part plans past 480 s.
# #2575 (2026-12-07): TestGKEMaxPodsPerNode2575 (210 s) and
# TestTerraformContainerMaxPodsPerNode2575 (255 s) take gke's fullest part
# from 472 s to 490 s at 28 parts: gke to 29, at most 480 s; and
# TestGKEServedMaxPodsPerNode2575 (150 s, a browser test) takes served's
# from 482 s to 487 s at 27: served to 28, at most 470 s (compat_part_items
# and compat_part_seconds, each part checked).
# #2572 (2026-12-07): computevms's restart probes,
# TestComputeReopenRestartSetup2572 (180 s) and
# TestComputeReopenAcrossRestart2572 (240 s), estimates (67-89 s and 45 s
# on a Mac, with room for CI's slower runners), pinned to the first part,
# whose PART1_SECONDS (140) are its two restarts: at 9 parts the fullest
# planned 530 s, at 10 490 s; computevms to 11, at most 437 s, the first
# 420 s (compat_part_items and compat_part_seconds, each part checked).
# #2679 (2026-12-11): a plain VM's tunnels ride the same stop and up, no
# third restart: TestComputeTunnelsRestartSetup2679 (60 s; 16 and 13 s on
# a Mac) and TestComputeTunnelsAcrossRestart2679 (60 s; 6 and 4 s) join
# the first part, and TestComputeReopenAcrossRestart2572 goes from 240 s
# to 120 s as measured (29 s on a Mac, 45 s before, under 9 s after a
# crash), so the first part still plans 420 s (180 + 120 + 60 + 60) at
# 11 parts, the others unchanged, at most 437 s.
# #2443 (2026-12-12), by compat_part_items over compat-durations.tsv:
# TestGKEPodsMasqueradeToAPublicSitePrefix2443 (370 s) and
# TestGKEPodsOverVLANAttachments2443 (170 s) take gke from 28 parts to 29
# (485 s at 28, 476 at 29); crossservice's three (430 s) leave its 27
# parts at most 480 s.
# Landing 202 (2026-12-12), by compat_part_items and compat_part_seconds
# over every member's rows, each part checked: gke 30 to 32 (491 s at 30,
# over 480 at 31, 476 at 32), sql 31 to 32 (481 s at 31, 465 at 32) and
# managedkafka 11 to 12 (496 s at 11, 468 at 12).
# alloydb 21 to 22 (#2621, 2026-12-12): its parts 20 and 21 took 13.1 and
# 12.2 minutes in main runs 47766943133 and 47796761772 at 450 s planned
# at most; at 22 the fullest plans 440 s, the others 430 at most
# (compat_part_items and compat_part_seconds, each part checked).
# Landing 203 (2026-12-13), by compat_part_items and compat_part_seconds
# over every member's rows and test lists, each part checked: memorystore
# 16 to 17 (#2458's and #2543's tests together: 490 s at 16, 464 at 17);
# alloydb keeps #2731's 22 parts, every other shard at most 480 s.
# #2454 (2026-12-12): MySQL's ML tests move from sql to alloydbai, with
# the 8.4 one added: alloydbai plans 495 s at 4 parts, 450 at 5 (each part
# checked by compat_part_items and compat_part_seconds); sql's parts plan
# at most 466 s without them.
# #2665 (2026-12-13): TestGKEAdditionalPodRanges2665 (180 s) and
# TestTerraformContainerAdditionalPodRanges2665 (450 s) take gke's fullest
# part to 485 s at 32 parts: gke to 33, at most 480 s (compat_part_items
# and compat_part_seconds, each part checked); and
# TestGKEServedPodRanges2665 (295 s, a browser test) takes served's
# fullest part to 481 s at 28: served to 29, at most 465 s.
# Landing 207 (2026-12-13): with #2683's TestGKEL4SyncOnlyWhenEnqueued2683
# (185 s, Landing 206) beside them, gke's fullest part plans 482 s at 33
# parts: gke to 34, at most 475 s (compat_part_items and
# compat_part_seconds, each part checked).
# #2566 (2026-12-13): TestCloudSQLDatabaseCenterIntegration2566's compat
# and browser rows (46 s and 26 s) take sql's fullest part to 481 s at 32;
# at 33 it plans 468 s (each part checked by compat_part_items and
# compat_part_seconds over the test lists).
# sql from 32 parts to 33 (#2666, 2026-12-13, by compat_part_items and
# compat_part_seconds, each part checked): TestCloudSQLMySQLVectorPreviewProcedures2666
# (103 s) took sql's parts to 482 s at 32; 33 plan at most 469 s.
# Landing 209 (2026-12-13): #2561's FQDN tests and #2562's packet
# mirroring tests together take vpcvms's fullest part to 482 s at 19
# parts: vpcvms to 20 (compat_part_items and compat_part_seconds, each
# part checked), at most 460 s.
# Landing 210 (2026-12-13): #2563's TestGKEControlPlaneToNodesUnderTheFirewall2563
# (300 s) takes gke's fullest part to 485 s at 34 parts: gke to 35
# (compat_part_items and compat_part_seconds, each part checked), at
# most 477 s.
# run from 22 parts to 29 (#2620, 2026-12-13): every part may plan its
# shard's COMPAT_PART_SECONDS at most (below), and run's is 360 s, not 480.
# At 22 parts run planned 467 to 469 s in every part, but run's start
# is the slowest of any shard: setup took 171 s in the median part of main
# runs 49123174743 and 49135698956 (up to 294 s; 111 s for every shard's
# median), its Cloud SQL ML images and vulnerability scanner included, and
# `up` 2 to 4.7 minutes (Knative), against about a minute elsewhere. Setup
# plus `up` plus 469 s is past the 13 minutes the tests may run to: run
# 4/22 (setup 291 s, `up` 280 s) and run 10/22 (setup 231 s, `up` 180 s,
# 371 s left for 469 planned) timed out in those runs, and 5 of run's 39
# parts there took over 12 of their 13 minutes. At 29 parts run plans at
# most 352 s (TestDataformPipelineConfig's part 420 s, that test alone),
# by compat_part_items and compat_part_seconds over the test lists.
# Landing 213 (2026-12-13): #2862's TestGKENodeLocalDNSUpdateKubeDNS2862
# and TestGKENodeLocalDNSUpdateCloudDNS2862 (420 s each) take gke's
# fullest part to 499 s at 35 parts and 490 s at 36: gke to 37
# (compat_part_items and compat_part_seconds, each part checked), at
# most 480 s.
# crossservice from 27 parts to 35 (#2620, main run 49154379545): it is
# the run shard's instance again, Knative and all, so its start is run's
# too (setup 140 to 153 s, `up` 128 to 141 s in that run), and at 27 parts
# it planned 466 to 469 s in every part, under the 480 s budget by only a
# few seconds. Part 18/27 planned 463 s; its 8 compat tests took 462 s, as
# TestRunDirectVPCEgressOverVLANAttachments2443 took 206 s against its 90
# s row (now 210 s), and its three browser tests were left 14 s. Its
# budget is run's 360 s: at 35 parts it plans at most 356 s, past the two
# parts that are one test each (TestCloudAsset2366Packages 480 s and
# TestComputeImageImportFromAVirtualDiskThroughTheGoClient 455 s).
# Landing 219 triage (2026-12-14): that VMDK and VHD test went past its
# part's 480 s (main run 49234822310, crossservice 2/35; 406 s in
# 49221467433), so it is two, a VMDK and a VHD, each planned at 300 s.
# With them every crossservice part planned 361 to 363 s at 35 parts, over
# its 360 s: crossservice to 36.
# Landing 222 triage (2026-12-14): main run 49317512828's sql 12/33
# planned 472 s (TestCloudSQLPhysicalBackupsMySQL57_2667 at 180 s,
# TestDataMigrationExistingDestinationThroughThePage at 102 s among
# them), but the physical backups test took 252.6 s and the tools
# container 92 s to start (11 s in main219's run of the same part), so the
# browser step had 89 s left for the migration test, which ran its last
# subtest at 88 s and timed out before its cleanup. With that test's row at
# 278 s (110 % of its time) sql stays at 33 parts, at most 477 s
# (compat_part_items and compat_part_seconds, each part checked), and the
# physical backups test (sql 5/33) and the migration test (sql 13/33) are
# no longer in one part.
# Landing 223 triage (2026-12-14): main run 49342179737's sql 6/33
# planned 473 s, but TestCloudSQLIAMGroupDatabaseRoles1524 took 100 s
# (56 s row) and the instance's start 136 s, so the browser step had
# 260 s for TestBackupDRComputeRestoresThroughThePages, whose body took
# 255 s and whose VM cleanup the deadline stopped. With their rows at
# 110 and 300 s sql stays at 33 parts, at most 479 s.
# Landing 214 (2026-12-13): #2880's TestGKENodeLocalDNSDefault2880 (360 s)
# takes gke's fullest part to 485 s at 37 parts: gke to 38
# (compat_part_items and compat_part_seconds, each part checked), at
# most 480 s (gke 6/38).
# #2838 (2026-12-16): TestMultiNICPacketMirroring2838 (200 s, an estimate)
# takes vpcvms's fullest part to 481 s at 20 parts: vpcvms to 21
# (compat_part_items and compat_part_seconds, each part checked).
# Landing 271 (2026-12-18): #3180's TestMemorystoreValkeyClusterAllNodesRestart3180
# (165 s, twice its 68-82 s on a Mac) takes memorystore parts 2, 5, 7 and 8
# of 20 to 484-486 s: memorystore to 21 (compat_part_items and
# compat_part_seconds, each part checked).
# Landing 258 (2026-12-17): #3112's TestValkeyReplacedNodeClusterIPDrains3112
# and #3138's TestValkeyDrainedNodeTLSVerifies3138 (250 s each, estimates)
# take nine of memorystore's 19 parts to 484-491 s: memorystore to 20
# (compat_part_items and compat_part_seconds, each part checked).
# #3180 and #3184 (2026-12-18): TestMemorystoreValkeyClusterAllNodesRestart3180
# (165 s) and TestMemorystoreValkeyClusterOneShardRestart3184 (130 s,
# estimates) take memorystore's 20 parts to 482-493 s: memorystore to 21,
# each part planning at most 465 s (compat_part_items and
# compat_part_seconds, each part checked).
# #3194 (2026-12-18): TestMemorystoreValkeyClusterMinorityShards3194 (130
# s, an estimate) takes memorystore's 21 parts to 478-481 s, over the 480 s
# budget: memorystore to 22, each part planning at most 462 s
# (compat_part_items and compat_part_seconds, each part checked).
# #3114 (2026-12-17): sql 7/36 ran 12.7 to 14.1 minutes in main runs
# 49995044167, 50040287564, 50075765438 and 50096994316 (ci-green's trend
# check), and localai 1/10 13.0. Their rows were refreshed from those runs'
# logs, each test at the larger of its row and its longest time there:
# #3027's, #2829's and #3047's MySQL tests (106 to 160 s) had no rows and
# were planned at 0 s beside 472 s of others, and
# TestCloudSQLDatabaseVersions and TestCloudSQLMySQL97_2829, whose subtests
# run in parallel, at their wall times (140 and 110 s);
# TestComputeReservationsAndBackupDRRestore3053's 468 s estimate is 280,
# 110 % of its longest (254 s). A sql part's job took 79 s more than its
# plan at the median of those 144 parts, 219 s at the 95th percentile and
# 293 s at most; a localai part's 88 s and 286 s. So sql plans at most
# 380 s a part (COMPAT_SHARD_PART_SECONDS): 48 parts, 376 s at most
# (about 9.9 minutes at the 95th percentile, 11.2 at the worst); and
# localai 360 s: 13 parts, 355 s at most (10.7 minutes at the worst), past
# TestEmbedContentEmbedsAVideosAudioTrackThroughThePredictionClient's part
# (443 s, that test alone). compat_part_items and compat_part_seconds,
# each part checked.
# #3147 (2026-12-17): sqlreplicas 2/21 took 12.6 minutes in main run
# 50194031041 (11.5 and 8.5 in 50180568585 and 50162727119; ci-green's
# trend check warned). Its rows were refreshed from those runs' logs, each
# test at the larger of its row and its longest time there (15 raised:
# TestCloudSQLPasswordAuthentication 326 to 365 s,
# TestCloudSQLExternalMySQLPhysical 280 to 312, TestCloudSQLReadPools 218
# to 249, TestCloudSQLBlueGreenDeploymentHA 151 to 176; the four whose
# subtests run in parallel, TestCloudSQLMySQLReplicaRestart2737,
# TestCloudSQLUpgradeWithReplicas, TestCloudSQLCascadingAndCrossRegion-
# Replicas and TestCloudSQLReadReplicasBeforePostgres12, measured by their
# wall times, as go reports 0 s for them); the tests with no row skip or take
# under 2 s. At 21 parts that planned up to 469 s. A sqlreplicas part's job
# took 134 s more than its tests at the median of those 63 parts, 234 s at
# the 95th percentile and 305 s at most (2/21 in 50194031041). So
# sqlreplicas plans at most 365 s a part (COMPAT_SHARD_PART_SECONDS): 27
# parts, 365 s at most, TestCloudSQLPasswordAuthentication's part (that
# test alone; about 10.0 minutes at the 95th percentile, 11.2 at the
# worst). The six parts took compat-b to 206, past its 200 with compat at
# 192: ci.yml's compat-c takes acceptance to remotehosts.
# compat_part_items and compat_part_seconds, each part checked.
# sqlreplicas from 27 parts to 28 (#3313, 2026-12-21): main run
# 50769867176's sqlreplicas 22/27 ran out of its time in
# TestCloudSQLReadPoolPrivateServiceConnect, its last test but one. Its
# runner was slow throughout: setup took 184 s (102 s in 50754768052's
# 22/27), prefetch and `up` 158 s (79), the tools container 69 s (about 10
# in the shard's other parts), so its tests started 417 s into the job,
# where the 270 sqlreplicas parts of main runs 50631739099 to 50769867176
# (ten runs) started theirs at 195 s at the median and 263 s at most
# otherwise; and TestCloudSQLHighAvailabilityBeforePostgres13's POSTGRES_9_6
# took 125 s (60 to 83 in the nine other runs). The plan had less room for
# such a runner than it showed: 22 of the shard's rows were under their
# longest passing time in those runs (TestCloudSQLCrossProjectReplica1524
# 34 against 44 s, TestCloudSQLReadPoolPrivateServiceConnect 127 against
# 134, and 138 s when the timeout stopped it; scripts/compat-durations.tsv)
# and TestCloudSQLMySQLHighAvailabilityML3276 (#3276, 97 to 125 s) had no
# row, so its part planned it at nothing. With the rows raised to those
# times, 27 parts plan up to 370 s; 28 plan at most 361 s, within the 365,
# but for TestCloudSQLPasswordAuthentication's part (379 s, alone).
# emulators from 14 parts to 15 (#3462, 2026-12-28): main run 52070500758's
# emulators 3/14 was refused on both its runners (359 and 320 s of setup, up
# in 186 and 148 s), the second one second short of its 461 planned seconds.
# scale from 9 parts to 10 (2026-12-29): its 9/9 took 12.7, 12.6 and 12.4
# minutes in main runs 52051372010, 52070500758 and 52292491515, the third
# over 12 in a row; at 9 parts each plans up to 458 s, at 10 at most 409 s
# but for the first's 452 (TestSecretTwoThousandVersions, one test).
COMPAT_SHARD_PARTS="storage:13 served:30 gke:39 gkeupgrade:8 computevms:14 vpcvms:21 run:31 crossservice:38 scale:10 emulators:15 memorystore:22 sql:48 sqlreplicas:28 alloydb:24 alloydbmetrics:8 acceptance:1 iam:5 localai:13 localaispeech:13 alloydbai:5 bqforecast:1 mgtimesfm:1 mgtimesfm1:1 remotehosts:6 managedkafka:12"
# COMPAT_PART_SECONDS: the most seconds of tests (compat_part_seconds) a
# part may plan, unless one test alone plans more (it cannot be split):
# 480 s, which with a median setup (about 110 s) and `up` (about 60 s)
# leaves a part about 2 minutes of its 13 for a slow runner. A shard whose
# setup and `up` take longer has a lower figure in COMPAT_SHARD_PART_SECONDS
# ("shard:seconds"). test/repo's TestCompatPartsFitTheirShardsTime holds
# every ci.yml shard's parts to it, which the landings had checked by hand,
# and nightly-sql-ephemeral.yml's (COMPAT_NIGHTLY_SHARDS).
# spark 380 s (#3295): a spark part's setup, from its job's start to its
# first test, took 284 to 459 s (median 367, 90th percentile 427) over the
# 120 parts of nightly runs 50068212017, 50304808949, 50489361596 and
# 50627798866, against the 310 s that 470 s plans left of 780, and 12
# to 16 parts a night reached their 13 minutes mid-test (50627798866: spark
# 15/31's TestDataprocSecondaryWorkerNames, its cluster still creating).
# The Spark images' pulls (median 79 s) now run behind the part's other
# setup and kindblock comes prebuilt (median 34 s), which leaves a part's
# tests about 460 s of its 780 at that 90th percentile: 380 s planned, the
# rest for the browser step's start and a slow runner's tests.
# dataflow 420 s: its parts' setup is about 5.5 minutes
# (COMPAT_NIGHTLY_SHARD_PARTS).
COMPAT_PART_SECONDS=480
COMPAT_SHARD_PART_SECONDS="run:360 crossservice:360 sql:380 localai:360 sqlreplicas:365 spark:380 dataflow:420"
# COMPAT_WALK_PHASE_SECONDS: what a walk-through phase (an own-instance
# browser test, w; scripts/remote-compute-shard.sh walkthrough) takes
# beside its test, which compat_part_seconds plans with the test's row:
# the two VMs' stand-ins, byocfakes, prefetch and the egress block's
# watches (13 to 21 s), `up` and the sample images (123 to 160 s), and the
# egress checks and cleanup after (about 25 s). Over the 19 phases of
# remotehosts 2/6 to 6/6 in main runs 49527542965, 49749187297,
# 49763715780, 49787124439 and 49923569636 a phase took 144 to 187 s more
# than its test's --- PASS time, and 381 to 567 s in all. Without it a walk-through part planned its test
# alone: main run 49923569636's remotehosts 6/6 passed "Check the time
# setup left" with 480 s left for 378 s planned, and its phase, about 430
# to 490 s on a typical runner, ran into the part's deadline (#3048).
COMPAT_WALK_PHASE_SECONDS=190
# #2623 part 4 (2026-12-06): TestComputeVMResourcesSurface2623 (140 s)
# and TestComputeManagedGroupsSurface2623 (60 s; 70 s and 25 s on a Mac,
# doubled for CI's runners) boot VMs: computevms, whose fullest part goes
# from 440 s to 460 s at 9 parts (compat_part_items and
# compat_part_seconds, each part checked). The part's five API-only tests
# take under 2 s each and run in served with no row.
# #2542 part 2 (2026-12-12): TestGKEEventWriteQueueOutage2542 (190 s)
# keeps gke at 28 parts, its fullest part planning 480 s (472 without
# it; compat_part_items and compat_part_seconds, each part checked).
# #2971 (2026-12-14): compat-durations.tsv re-timed from main runs
# 49406700312, 49383339891 and 49362052346 took sql's parts to 495 s at 33,
# memorystore's to 487 at 18, gke's to 485 at 38, served's to 481 at 29,
# and run's and crossservice's to 374 and 373 against their 360 s. The
# fewest parts that fit (one fewer fails each): sql 35 (at most 466 s),
# memorystore 19, gke 39 (477), served 30, run 31 and crossservice 38 (353).
COMPAT_NIGHTLY_SHARDS="spark dataflow"
# #2276 (2026-12-12): at 43 parts every dataflow part planned 421 to 480 s
# (19,444 s in all), but a part's instance and tools take about 5.5
# minutes of its 13 before its tests, even with the templates' builds
# fetched alongside: at 50 every part but the two that hold
# TestGcloudDataflowYAMLRun or TestGcloudDataflowYAMLRunJavaProvider (480
# s each, alone) plans at most 420 s.
# spark from 31 parts to 40 (#3295): with its rows raised to their longest
# in the four nightly runs above (35 rows; a test stopped by the deadline
# counted at its time when stopped where that is more), 31 parts planned
# up to 495 s; 38 plan 388 s, and 40 at most 367 s, within spark's 380 s
# (compat_part_budget), but for the tests over it, each in a part alone,
# which no count splits (TestDataprocHDFSHAStoppedMasters 450,
# TestDataprocHDFSHighAvailability 425, TestDataprocHDFSLifecycle 422,
# TestDataprocRangerComponentHDFS, Hive and YARN 420,
# TestDataprocHadoopHivePigJobs 403, TestDataprocWorkflowTemplates 390).
COMPAT_NIGHTLY_SHARD_PARTS="spark:40 dataflow:50"
# The measured seconds of each test, by shard and kind (c compat, b browser,
# w a browser test on an instance of its own, x a step of the shard's), that
# compat_part_items balances the parts by; scripts/compat-durations.sh
# writes it from a run's compat-log artifacts.
COMPAT_DURATIONS=${COMPAT_DURATIONS:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/compat-durations.tsv}
# The on-demand image groups (#2696) ci.yml's compat prefetches store: the
# default groups less those its parts get from artifacts of their own,
# mysql and postgres (node-images-<group>, which test/tools/kindblock
# imports into a node on its first pull) and compute (vm-image-<family>,
# CLOUDBURROW_VM_IMAGES). With them, each sql and sqlreplicas part
# downloaded a 5.6 GB instance-images-<shard> (1.9 GB before; 89 s against
# 22 s, setup 214 s against 87 s: main run 49075073682's sql 32/32 ran out
# of its part's time 1 s past its tests' 461 s), and the instance-images
# job built the VM images from the distributions' mirrors inside its 6
# minutes: sqlreplicas' and alloydb's failed on a slow Rocky Linux mirror,
# and sqlreplicas 1/21 then prefetched everything itself for 10 minutes and
# had 9 s left for its tests.
CI_PREFETCH_ON_DEMAND=--on-demand=gke,dataflow,dataform
# The shards whose instance serves Compute Engine for its networks (the
# networks and ranges Memorystore, Cloud SQL and AlloyDB
# check against it), not for its VMs: a part of one of them downloads
# Compute Engine's VM images (the three vm-image-* artifacts, about 940 MB)
# only when one of its tests boots a VM, that is matches
# COMPAT_VM_IMAGE_TESTS (compat_part_vm). Main run 49089741994 downloaded
# them in all 17 memorystore and 21 sqlreplicas parts, and memorystore
# 13/17 and sqlreplicas 1/21 ran out of setup's 10 minutes on a slow disk.
# test/repo's TestEveryPartThatBootsAVMLoadsTheVMImages holds the list to
# the tests' code (an image project, an instance create or template,
# transitively through the helpers they call).
COMPAT_VM_SIDE_SHARDS="memorystore sql sqlreplicas alloydb alloydbmetrics"
COMPAT_VM_IMAGE_TESTS='^Test(AlloyDBPrivateIPReachableFromAVM|BackupDRComputeCMEKVaultRoundTrip|BackupDRComputeRestoresThroughThePages|BackupDRComputeVMAndDiskRoundTrip|BackupDRRegionalDiskRoundTrip|BackupDRRestoreEncryptionKeys1524|BackupDRRestoreInstanceEncryptionKey2568|ComputeReservationsAndBackupDRRestore3053|BackupDRVMRestoreHyperdiskPerf2491|CloudSQLConnectorEnforcementAndReplica1524|CloudSQLConnectorsPSCJavaPythonNodeMySQL2348|CloudSQLConnectorsPSCJavaPythonNodePostgres2348|CloudSQLMySQLVectorPrivateIPFromAVM2545|CloudSQLPrivateIPAndPSCReachableFromAVM|CloudSQLReadPoolConnectorPSCMySQL|CloudSQLReadPoolConnectorPSCPostgres|CloudSQLReadPoolPrivateServiceConnect|DataMigrationGenerateSshScriptRuns|GcloudBackupDRRestoreCompute|TerraformBackupDRCompute|ValkeyPscEndpointsFromAVM2543|VectorSearchPrivateEndpointsFromAVM)$'
# The compat tests' own images (test/compat/testdata/<name>, built from
# their Dockerfiles with Maven, pip and npm installs), which ci.yml's and
# nightly-sql-ephemeral.yml's test-images job builds once a run
# (.github/scripts/test-image.sh, #2806) and a part that runs one of the
# tests in its COMPAT_TEST_IMAGE_TESTS_<name> loads (compat_part_test_images);
# no test builds one in CI (CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES). Each
# part built them inside the test before, 34 s to 3 minutes of its 480 s, and
# main run 49089741994's sqlreplicas 2/21 stalled in one for 6 minutes.
# test/repo's TestTestImagesArePrebuiltAndLoaded holds each list to the tests
# that call the image's helper (prebuiltTestImage's callers), transitively.
COMPAT_TEST_IMAGES="sqlpscconnectors alloydbconnectors egress envdns dmsmysql dmspostgres xtrabackup80 solr curl predictor"
COMPAT_TEST_IMAGE_TESTS_sqlpscconnectors='^TestCloudSQLConnectorsPSCJavaPythonNode(MySQL|Postgres)2348$'
COMPAT_TEST_IMAGE_TESTS_alloydbconnectors='^TestAlloyDBConnectorsSendRealSQL$'
COMPAT_TEST_IMAGE_TESTS_egress='^(TestEnvResolvesNoGoogleName|TestServedClientsSendNothingOffTheMachine)$'
COMPAT_TEST_IMAGE_TESTS_envdns='^TestEnvResolvesNoGoogleName$'
# The Database Migration Service tests' sources (and the AlloyDB pooler
# test's psql) ran Docker Hub images the runner's Docker lacked, and so
# pulled them inside the test (#3203): each test that starts a source of
# either engine (startDMSSource and startDMSSourceWith take both) loads
# both.
COMPAT_TEST_IMAGE_TESTS_dmsmysql='^Test(DataMigration(CloudSQLDestinationCMEK|GenerateSshScriptRuns|MySQLClientCertReverseSSH|MySQLDumpPath|MySQLExistingInstanceNoGTID|MySQLPhysical|MySQLPhysicalML3278|MySQLToCloudSQL|PostgresAlloyDBSelectedDatabasesCMEK|PostgresCloudSQLSelectedDatabases|PostgresExistingAlloyDBObjects|PostgresToAlloyDB|PostgresToCloudSQL|PostgresVerifiedSSLForwardSSH|RegionalCloudSQLDestination)|GcloudDatabaseMigration|DataMigrationPhysicalThroughThePage)$'
COMPAT_TEST_IMAGE_TESTS_dmspostgres='^Test(AlloyDBPoolerStatsConsole2386|DataMigration(CloudSQLDestinationCMEK|GenerateSshScriptRuns|MySQLClientCertReverseSSH|MySQLDumpPath|MySQLExistingInstanceNoGTID|MySQLPhysical|MySQLPhysicalML3278|MySQLToCloudSQL|PostgresAlloyDBSelectedDatabasesCMEK|PostgresCloudSQLSelectedDatabases|PostgresExistingAlloyDBObjects|PostgresToAlloyDB|PostgresToCloudSQL|PostgresVerifiedSSLForwardSSH|RegionalCloudSQLDestination)|GcloudDatabaseMigration|DataMigration(CloudSQLSelectedDatabases|ExistingDestination|RegionalPSCAndScript|SelectedDatabases)?ThroughThePage)$'
# #3207: the browser tests' Database Migration Service sources and the
# physical migrations' XtraBackup (compat and browser), the AlloyDB external
# search check's Solr and the plain env file test's curl, each run by its
# registry reference before and so pulled inside the test.
COMPAT_TEST_IMAGE_TESTS_xtrabackup80='^TestDataMigration(MySQLPhysical|MySQLPhysicalML3278|PhysicalThroughThePage)$'
COMPAT_TEST_IMAGE_TESTS_solr='^TestAlloyDBExtensionsPostgres1[4-8]$'
COMPAT_TEST_IMAGE_TESTS_curl='^TestAContainerListsBucketsFromPlainEnvFile$'
# #3333: the Vertex custom prediction container (buildPredictor, the
# browser's loadPredictor), which each test built under Harness.Context's
# minute: main run 50855942941's scale 6/9 killed the build at 60 s.
COMPAT_TEST_IMAGE_TESTS_predictor='^Test(CloudRunPredictorAnswersOnlinePredictionInTheBrowser|Console(ExplainMatchesThePredictionClient|OnlinePredictionThroughTheConsoleAPI)|Prediction(ClientReachesACustomEndpoint|DeadlineBoundsASlowPrediction|EndpointDeletionIsComplete|EndpointServesTheVertexContract|StartupFailureIsReported)|V1Beta1PredictionClientOnCustomContainers2623)$'
# The fixture images compat tests build themselves whose builds fetch from
# Maven Central (#2916), and the tests that build each: a part with one of
# those tests fetches the fixture's Maven downloads first
# (compat_part_maven_fixtures; ci.yml's "Fetch the fixtures' Maven
# downloads", .github/actions/maven-downloads), once a pin, and the test
# hands them to its build (test/compat's mavenDownloadsArgs). Main run
# 49209574142 lost the relayclients build to Maven Central in all three
# tries. And the poms compat tests resolve with Maven in a container they
# run (#2918, test/compat's mavenCopyDependencies, which mounts
# MAVEN_DOWNLOADS_<NAME>): testdata/dataflowjava, dataflowexpansion and
# dataflowjdbc, whose tests run in nightly-sql-ephemeral.yml's dataflow
# parts, which fetch them the same way. test/repo's
# TestNoJobFetchesFromMavenCentralBeyondItsCache holds each list to the
# tests that build or resolve the fixture, transitively.
COMPAT_MAVEN_FIXTURES="relayclients pkgtools dataflowjava dataflowexpansion dataflowjdbc"
COMPAT_MAVEN_FIXTURE_TESTS_relayclients='^TestRelayServesOfficialClientsByName(OnGKE)?2689$'
COMPAT_MAVEN_FIXTURE_TESTS_pkgtools='^TestCloudAsset2366Packages$'
COMPAT_MAVEN_FIXTURE_TESTS_dataflowjava='^TestJavaDataflow'
COMPAT_MAVEN_FIXTURE_TESTS_dataflowexpansion='^Test(PythonDataflow(BigtableRead|BeamYAMLJavaProvider)|GoDataflowBigQuery(Read)?)$'
COMPAT_MAVEN_FIXTURE_TESTS_dataflowjdbc='^(TestDataflowProvidedJdbcToBigQuery|TestDataflowProvidedDataplex)$'
# The compat tests that download a pinned Apache release (#2922, test/compat's
# apacheDownload: HBase's, for the Bigtable change streams to HBase
# template): a part with one fetches the Apache downloads first
# (compat_part_apache_downloads, .github/actions/apache-downloads), once a
# pin, into APACHE_DOWNLOADS, where the test finds them; the test binary,
# behind gocage, cannot reach Apache. test/repo's
# TestNoJobFetchesFromApacheBeyondItsCache holds the list to the tests
# that reach apacheDownload, transitively.
COMPAT_APACHE_DOWNLOAD_TESTS='^TestDataflowProvidedBigtableChangeStreamsToHBase$'
# The AlloyDB server versions each test starts (#2621), which
# compat_part_alloydb_majors reads.
ALLOYDB_VERSIONS=${ALLOYDB_VERSIONS:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/test/alloydb-versions.tsv}

# The DataflowTemplates modules each test COMPAT_DATAFLOW_TEMPLATE_TESTS
# selects launches templates from (#2276), which a nightly dataflow part
# fetches the builds of, rather than all 22 modules' (23.7 GB, 4 to 6
# minutes of the part's 13 in run 49036253171). test/repo holds the file
# to the tests' sources.
COMPAT_DATAFLOW_MODULES=${COMPAT_DATAFLOW_MODULES:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/compat-dataflow-modules.tsv}

# compat_dataflow_modules <c-file>: the slugs (the module with / as -) of
# the modules the tests in <c-file> (one a line) need, sorted, once each;
# nothing when none launches a provided template. It fails on a template
# test with no row, which a part would otherwise build with Maven for
# longer than it may run.
compat_dataflow_modules() {
  [ -r "$COMPAT_DATAFLOW_MODULES" ] || { echo "compat_dataflow_modules: no $COMPAT_DATAFLOW_MODULES" >&2; return 1; }
  LC_ALL=C awk -F '\t' -v tmpl="$COMPAT_DATAFLOW_TEMPLATE_TESTS" -v modfile="$COMPAT_DATAFLOW_MODULES" '
    BEGIN {
      while ((getline line < modfile) > 0) {
        if (line ~ /^#/ || line == "") continue
        split(line, f, "\t")
        row[f[1]] = f[2]
      }
    }
    $1 ~ tmpl {
      if (!($1 in row)) { print "compat_dataflow_modules: " $1 " launches provided templates but has no row in " modfile > "/dev/stderr"; bad = 1; next }
      n = split(row[$1], m, " ")
      for (i = 1; i <= n; i++) { s = m[i]; gsub("/", "-", s); want[s] = 1 }
    }
    END {
      if (bad) exit 1
      for (s in want) print s
    }' "$1" | LC_ALL=C sort
  return "${PIPESTATUS[0]}"
}

# The crossservice shard's tests (COMPAT_CROSSSERVICE_TESTS), which the run shard skips:
# Eventarc's, whose triggers route events from Cloud Storage, Pub/Sub,
# Firestore, Datastore, Memorystore and Cloud Audit Logs to Cloud Run, GKE
# and Workflows (about 620 s), and Artifact Registry's cleanup policies
# (240 s, CLOUDBURROW_ARTIFACT_REGISTRY_CLEANUP_INTERVAL): the run shard
# reached its 60m in main run 44740769561 with Landing 160's tests, and
# TestWorkflowsCustomerManagedKey, three Workflows tests and the restart
# probes after it ran in no shard. And the tests that need services no
# other shard serves together, by name: Storage Insights' dataset
# configurations and activity views (Cloud Storage with BigQuery), Storage
# Batch Operations' rewrite to a Cloud KMS key, Cloud Storage's Data Access
# audit logs (Cloud Logging), Pub/Sub's BigQuery subscriptions and gcloud's
# message storage policy (Pub/Sub with BigQuery and Service Usage), and
# BigQuery and Firestore refused while disabled (Service Usage); Cloud
# KMS Inventory's protected resources (#2053: a CMEK bucket and a BigQuery
# dataset beside the key, through the client and gcloud), and Firestore's
# and Cloud Tasks' metrics in Cloud Monitoring (#2050, Firestore or Cloud
# Tasks with Monitoring), and Cloud Asset's analyzeIamPolicyLongrunning to
# BigQuery (#2112, Resource Manager with BigQuery), and its analysis of
# Pub/Sub topics and Cloud Run services under a scope (#2112, Resource
# Manager with Pub/Sub and Cloud Run), which no other shard serves together;
# and Cloud Asset Inventory's inventory of those services (#2361): its
# listing, search, history and relationships across Cloud Storage,
# Pub/Sub, Cloud KMS and IAM, its export to BigQuery, and its Compute
# Engine, Cloud SQL and Cloud Run, and Kubernetes Engine assets
# (TestCloudAsset2361*; its feed, its export to Cloud Storage and its gcloud
# and Terraform tests need only Resource Manager, Cloud Storage and Pub/Sub,
# and run in the storage shard); and round 2's (#2366) queryAssets on
# BigQuery, through the client and gcloud, and its sources of Secret
# Manager, Cloud Tasks, Cloud Scheduler and Cloud Logging
# (TestCloudAsset2366MoreSources), which no other shard serves together;
# its analyses need Resource Manager alone and run in the storage shard.
# Round 3's (#2366) sources, each made through its own client and found by
# listAssets, searchAllResources and queryAssets, its updates and deletions
# in the history and a feed (TestCloudAsset2366Sources), across IAM,
# Resource Manager's tags and liens, Logging, Secret Manager, Cloud Tasks,
# Cloud Scheduler, Cloud DNS, Service Directory, firewall policies,
# Dataform, Cloud Run, Workflows, App Hub, Cloud Monitoring, Artifact
# Registry, Eventarc and Vertex AI, which only this shard serves together.
# Round 5's (#2366) sources the same way (TestCloudAsset2366Round5):
# Certificate Manager, Network Security, Network Services and Serverless
# VPC Access on the Compute Engine port, API Keys, Service Usage, Cloud
# Monitoring's channels, snoozes, uptime checks and dashboards, Cloud
# Build's pools and 2nd-gen connections and Cloud Run's worker pools; and
# BigQuery sharing's and the Data Transfer Service's in
# TestCloudAsset2366BigQuerySources, as ANALYTICSHUB and DATATRANSFER.
# Round 6's (TestCloudAsset2366Round6 and its gcloud and Terraform tests):
# Document AI and Workbench on RUN_LOCALAI, Cloud Build's builds, Storage
# Transfer's jobs (as STORAGE_TRANSFER), Eventarc's Google channel
# configuration, an organization's address groups, an authorization
# policy on a forwarding rule, and GKE Hub's memberships and features; and
# Artifact Registry's Maven, npm and Python packages, uploaded by mvn, npm
# and twine in the package tools' container (TestCloudAsset2366Packages).
# And Compute Engine with Cloud Storage or Cloud Run (#2245): image import
# from a Cloud Storage tarball and a virtual disk, booted as VMs, and Cloud
# Run's Serverless VPC Access connectors and Direct VPC egress to VMs
# (TestRun*2140), as COMPUTE, and a Cloud Run service resolving a VM by a
# Cloud DNS private zone's name through its Direct VPC egress (#2350,
# TestCloudRunResolvesPrivateZones2350), and a Cloud Run job's (round 3,
# TestCloudRunJobResolvesPrivateZones2350); and the Vertex AI Pipelines jobs,
# schedules (#2173) and resolver and limits (#2205), whose tasks run in the pipeline task image ci.yml
# pulls for this shard, on the Vertex AI endpoint Cloud Run starts, and
# Agent Platform's custom and pipeline jobs, and datasets and training
# pipelines, through Terraform (#1578 rounds 9 and 10), whose jobs and
# pipelines run in that image.
# And Cloud Run's own tests (TestRun*) with gcloud's and Terraform's of
# Cloud Run and Cloud Functions (about 1,430 s): main run 44905534820 cancelled the run
# shard at its 90m, its suite at 4,021 s (3,157 s in 44858607986) and its
# browser step at 22 minutes of its 30m once #2123 moved Cloud Build's and
# the Logging console rounds' browser tests there; crossservice was 29m.
COMPAT_CROSSSERVICE_TEST_NAMES="ArtifactRegistryCleanupPolicies
  CloudAssetAnalyzeIamPolicyLongrunningBigQuery CloudAssetAnalyzeIamPolicyServiceResources
  CloudAsset2361InventoryAcrossServices CloudAsset2361ExportToBigQuery CloudAsset2361ComputeEngine
  CloudAsset2361CloudSQLAndRun CloudAsset2361KubernetesEngine
  CloudAsset2366QueryAssets CloudAsset2366MoreSources GcloudAsset2366Query CloudAsset2366Sources
  CloudAsset2366MoreVerified CloudAsset2366BigQuerySources
  FirestoreDocumentMetrics FirestoreStreamMetrics GcloudKMSInventory
  KMSInventoryCountsCMEKResources TasksQueueMetricsInCloudMonitoring
  GcloudPubSubTopicStoragePolicyUpdate GcloudStorageInsightsDatasetConfigs
  PubSubBigQuerySubscriptionPermissionDenied ServiceDisabledBigQuery
  ServiceDisabledFirestore StorageBatchOperationsRewriteToKMSKey
  StorageDataAccessAuditLogs StorageDataAccessAuditLogsOffByDefault
  StorageInsightsActivityViews StorageInsightsDatasetConfigChecks
  StorageInsightsLinkedDataset TerraformStorageInsightsDatasetConfig
  ComputeImageImportFromCloudStorageThroughTheGoClient ComputeImageImportFromAVirtualDiskThroughTheGoClient
  ComputeImageImportFromAVHDThroughTheGoClient
  VertexAIPipelineJobs VertexAIPipelineSchedules VertexAIPipelineResolverAndLimits
  CloudRunResolvesPrivateZones2350 CloudRunJobResolvesPrivateZones2350 CloudAsset2361ComputeRelationships
  CloudAsset2395KubernetesExportAndFeeds
  CloudAsset2366Round5 GcloudAsset2366Round5 TerraformCloudAsset2366Round5
  CloudAsset2366Round6 GcloudAsset2366Round6 TerraformCloudAsset2366Round6 CloudAsset2366Packages
  TerraformAgentPlatformCustomJobAndPipeline
  TerraformAgentPlatformDatasetAndTrainingPipeline"
COMPAT_CROSSSERVICE_TESTS="^Test((Gcloud|Terraform|GcloudAndTerraform)?Eventarc[A-Za-z0-9_]*|((Gcloud|Terraform)(Run|CloudRun|CloudFunctions)|Run)[A-Za-z0-9_]*|$(echo "$COMPAT_CROSSSERVICE_TEST_NAMES" | tr -s ' \n' '||' | sed 's/^|//; s/|$//'))\$"

# The sqlreplicas shard's tests, by name: every Cloud SQL test of high
# availability, read replicas, blue-green deployments, external primaries,
# switchover, demotion, failover, promotion and read pools (#1524); and Cloud SQL's networking
# with Compute Engine (#2141), SQL_COMPUTE here: private IP, Private
# Service Connect endpoints, a VM reaching both, the Network Connectivity
# API's service connection policies and the automatic endpoints made
# through them, and managed connection pooling, which the sql shard (near
# its COMPAT_TIMEOUT) had no time left for.
COMPAT_SQL_NETWORK_TESTS='^Test(CloudSQLZonesPrivateIPAndPSCEndpoints|CloudSQLPrivateIPAndPSCReachableFromAVM|CloudSQLPSCAutoConnections|CloudSQLPSCAutoConnectionStatuses2348|CloudSQLConnectorsPSCJavaPythonNode(Postgres|MySQL)2348|CloudSQLManagedConnectionPooling|CloudSQLMySQLManagedConnectionPooling|CloudSQLConnectionPoolingMetrics|CloudSQLMySQLVectorPrivateIPFromAVM2545|NetworkConnectivity[A-Za-z]*)$'
# And, for the same reason (the sql shard's suite reached its 60m in the
# nightly ephemeral run of Landing 169, at 3,504 s of tests): the
# password authentication test, an instance of every Cloud SQL version
# (#2208), and Backup and DR's Compute Engine round trips (#1433, #2206,
# #2321).
COMPAT_SQL_HEAVY_TESTS='^Test(CloudSQLPasswordAuthentication|BackupDRComputeVMAndDiskRoundTrip|BackupDRRegionalDiskRoundTrip|BackupDRComputeCMEKVaultRoundTrip)$'
COMPAT_SQL_REPLICA_TESTS='^Test[A-Za-z]*SQL[A-Za-z0-9]*(HighAvailability|Replica|ReadPool|BlueGreen|External|Switchover|Demote|Failover|Promote)|'"$COMPAT_SQL_NETWORK_TESTS"'|'"$COMPAT_SQL_HEAVY_TESTS"
# The alloydb shard's tests: AlloyDB's own, gcloud's and Terraform's, Backup
# and DR's of AlloyDB, and Database Migration Service's, whose destinations
# are this instance's Cloud SQL instances and AlloyDB clusters.
COMPAT_SQL_ALLOYDB_TESTS='^Test(AlloyDB|GcloudAlloyDB|TerraformAlloyDB|BackupDRAlloyDB|DataMigration|GcloudDatabaseMigration|Datastream)[A-Za-z0-9_]*$'
# And alloydbmetrics, the instance a fourth time, for pgAudit's and read
# pool autoscaling's tests (#2278), about 400 s (an autoscaled pool starts
# a server for each node it adds), which the alloydb shard skips: it was
# already past 15 minutes. And google_ml_integration's (#2285), against
# model endpoints on the runner, with its node/mlintegration metrics:
# the three about 420 s, the shard about 500 s on an M-series Mac. And
# pgAudit on the default version, PostgreSQL 18 (#2291), which builds
# pgAudit 18.0's image. And the replication metrics (#2261): a primary, a
# read pool and a secondary cluster's instance, three servers. And
# advanced query insights (#2353): a PostgreSQL 16 primary restarted twice
# and a secondary cluster.
COMPAT_SQL_ALLOYDB_METRICS_TESTS='^TestAlloyDB((PgAudit|ReadPoolAutoscaling)2278|MLIntegration2285|PgAudit18Default2291|(Replication|Pool)Metrics2261|AdvancedQueryInsights2353|TrackClientAddress2353|QueryForwarding2354|PoolerStatsConsole2386)$'
# And alloydbai (#2287), an instance of the localai shard's build and
# models with AlloyDB and Cloud Monitoring, for google_ml_integration's
# calls of Agent Platform models, which CloudBurrow answers from that
# instance's local endpoint (EmbeddingGemma and the generation model): a
# cluster, its primary and a few generations, about 300 s, which the alloydb
# shard skips (no local models there) and no other shard runs. And the
# rest of AlloyDB AI (#2286) on a POSTGRES_18 cluster: auto embeddings,
# the cursor forms, ai.extract and ai.classify, optimized ai.if's proxy
# models and their metrics. And ai.forecast (#2288) with TimesFM 2.5
# deployed from Model Garden on the instance's cluster, whose pod installs
# PyTorch's CPU build and timesfm and downloads the 925 MB checkpoint.
# And the proxy models' periodic retraining (#2289): a 16-vCPU primary
# resized to 32, retraining one model a minute, about 250 s. And the
# AlloyDB Omni engine's model relay (#2290), with the official Go clients
# standing in for Omni's ML agent (no test runs Omni) on the same local
# models: a cluster, its primary, a few calls and their series, 228 s
# measured 2026-12-02 on Docker Desktop arm64; alloydbai went from 3 parts to 4 with it.
# And Cloud SQL for MySQL's Vertex AI integration (#2428) on MySQL 8.0 and
# 8.4 (#2454): mysql.ml_embedding's vector checked against the official
# PredictionClient's on the same local endpoint, which the sql shard has
# not (there it only reached the gateway), about 120 s each. And a fresh
# MySQL 8.0 server without the setting, and its read replica, which have
# both functions too (#2732).
COMPAT_ALLOYDB_AI_TESTS='^Test(AlloyDB(AgentPlatformModels2287|AIRemainder2286|AIForecast2288|AIProxyRetraining2289|OmniModelRelay2290)|CloudSQLMySQLML(Integration(2428|84_2454)|EveryServer2732))$'
# And bqforecast (#2293): BigQuery's AI.FORECAST, AI.DETECT_ANOMALIES and
# AI.EVALUATE on the instance's own TimesFM 2.5, which the first call
# starts on its cluster (PyTorch's CPU build, timesfm and the 925 MB
# checkpoint), with the console's query editor and bq: about 90 s of
# start and 10 s of queries on an M-series Mac. The emulators shard runs
# the test too, without CLOUDBURROW_TEST_TIMESFM, and it skips there.
# And TestBigQueryGatedModels2295 (#2295): TimesFM 3.0, multivariate
# AI.FORECAST and AI.EVALUATE's TabFM form, whose models' non-commercial
# licences only the end user may accept: never accepted here. The shard's
# instance runs CLOUDBURROW_TEST_GATED_MODEL_FIXTURE's fake hub (bytes
# that are not the checkpoints, which fail their pinned hashes) and stub
# model; the emulators shard runs its refusals alone.
COMPAT_BQ_FORECAST_TESTS='^TestBigQuery(AIForecast2293|GatedModels2295)$'
# And managedkafka (#2358): Managed Service for Apache Kafka's clusters,
# each three Apache Kafka brokers on the instance's cluster, through the
# official Go client, franz-go over SASL_SSL, gcloud and Terraform: about
# 40 s a cluster on an M-series Mac (the first pulls the 230 MB image).
# Round 2 adds ACLs, sessions, a pod client, resizing (rolling restarts)
# and Managed Kafka Connect, whose first Connect cluster in a part builds
# the workers' image (the connector plugins, 260 MB of downloads). Round 3
# adds CMEK, mTLS and the BigQuery Sink, and runs three Connect workers.
# Round 4 adds Debezium's PostgreSQL source on the instance's Cloud SQL
# (a PostgreSQL server and the workers' 1.25 GB image) and public
# clusters and the brokers' disk. Round 5 adds a VM on a cluster's subnet
# and the brokers' sized disks: seven parts (scripts/compat-durations.tsv).
# Round 6 adds a full broker disk, Debezium against a private IP and the
# schema registry (its serializer round trip on a cluster of its own).
COMPAT_MANAGED_KAFKA_TESTS='^Test(ManagedKafka|GcloudManagedKafka|TerraformManagedKafka)[A-Za-z0-9]*$'
# And mgtimesfm and mgtimesfm1 (#2292): Model Garden's TimesFM publisher
# models deployed through the official ModelGardenClient, each pod
# installing its timesfm runtime and downloading its checkpoint from
# Hugging Face anonymously, then Predict with timestamps, freq and
# covariates. mgtimesfm deploys TimesFM 2.0 (2.0 GB; 194 s of test on an
# M-series Mac, cold), mgtimesfm1 TimesFM 1.0 (814 MB, 122 s) and 2.5
# (925 MB, 90 s), so that each shard stays inside 15 minutes on a runner.
COMPAT_MG_TIMESFM_TESTS='^TestModelGardenTimesFM2Publisher2292$'
COMPAT_MG_TIMESFM1_TESTS='^TestModelGardenTimesFM(1Publisher|25Covariates)2292$'

# The console's headless-browser suite (#594) runs in the storage, run,
# emulators, memorystore and sql shards: the Cloud KMS and Cloud Run
# screens are served only by the run shard's instance (#700), as are Cloud
# Logging's admin screens (TestLoggingAdmin*, #1226), and Secret Manager's
# screens (TestSecretManager*, #1850), whose regional secrets and CMEK need
# its Cloud KMS, and Eventarc's (TestEventarc*, #1877), whose triggers
# deliver to a Cloud Run service, and Document AI's and Speech-to-Text's
# (TestDocumentAI*, TestSpeech*, #1930), served by the local AI
# endpoint Cloud Run starts, and Workflows' (TestWorkflows*, #1986), whose
# instance is the run shard's, and Dataform's (TestDataform*, #2105) and Colab Enterprise's (TestColab*, #2105) and Workbench's
# (TestWorkbench*, #2173) and Vertex AI Pipelines' and ML Metadata's
# (TestVertexAIPipeline*, TestVertexAIMetadata*, #2205; TestVertexAITraining*, TestVertexAIDatasets*, #2210; Vector Search, TestVectorSearch*, #2360), whose
# invocations run on its BigQuery, and App Hub's (TestAppHub*, #2110) and Developer
# Connect's (TestDeveloperConnect*, #2105, on the Run port), served
# only by the run shard's instance; the BigQuery,
# Firestore, Datastore (#854) and Spanner screens and the Bigtable screen's
# actions (#1198) only by the emulators shard's; the Memorystore screens
# only by the memorystore shard's (#1568); and the Cloud SQL screens, MySQL
# (#868) and PostgreSQL (#995), only by the sql shard's (#1472), as is
# Certificate Authority Service beside Cloud KMS and Cloud Storage, for its
# Cloud KMS CA keys, CMEK pools and publishing buckets (TestPrivateCAKMS*,
# #1834). The tests these name run there and the rest in storage. The scale
# shard (#1821) runs no browser test: the Cloud Run screens stay in run,
# whose instance serves the services they read back.
# The accessibility audit (#1604) follows the same split: its Cloud Storage,
# Pub/Sub and Logs Explorer pages run in storage, and
# TestBigQueryScreensAreNamedAndLegible and TestBigQueryTransferScreensMeetWCAG
# (#1948) in emulators; the rest of the
# console's screens are TestCloudRunAndCICDScreensMeetWCAG (run),
# TestDocumentAIAndSpeechScreensMeetWCAG and
# TestSpeechAdaptationScreensMeetWCAG (run),
# TestCloudSQLAndBackupDRScreensMeetWCAG (sql),
# TestSpannerAndTheEmulatorScreensMeetWCAG (emulators),
# TestMemorystoreScreensMeetWCAG (memorystore) and
# TestSecretsSchedulerTasksProjectsIAMAndAIScreensMeetWCAG (storage, which
# serves Secret Manager, Cloud Scheduler and Cloud Tasks).
# The served shard's instance serves the Kubernetes Engine API (#1913), so
# the test that makes a cluster through the pages runs there, and
# TestKubernetesEnginePagesThroughTheBrowser, which holds with and without
# the API, runs there as well as in storage. Only the first is kept out of
# storage (COMPAT_BROWSER_SERVED_ONLY_TESTS), where it would skip. The
# served shard serves the Compute Engine API too, so the VPC network and
# Compute Engine pages' tests (TestVPCNetwork*, #1936; TestComputeEngine*,
# #1965, which boots a VM) run there and only there. Agent Platform's Model
# Registry and Endpoints screens are drawn only where Cloud Run is served,
# which starts the local AI endpoint they call (#1940): their test,
# TestModelRegistryAndEndpointsThroughThePages, runs in run, as the scale
# shard runs no browser test. So do Cloud Build's (TestCloudBuild*, #2074,
# #2077), whose screens are drawn where Cloud Run serves Cloud Build, and
# the Logging console rounds (TestLoggingConsole*, #2021, #2031, #2032),
# whose Log Analytics screen needs BigQuery beside Cloud Logging and Cloud
# Monitoring, which only the run shard's instance serves together.
# Cloud Trace's pages (TestTraceExplorer*, #2118) and the Compute Engine
# Permissions panel (TestComputePermissions*, #2125, which needs Compute
# Engine) run in served, and only there, as do Cloud Load Balancing's
# pages (TestLoadBalancing*, #2153). The Cloud Storage picker over
# Document AI and Speech-to-Text (TestStoragePicker*, #2097), whose screens
# are drawn where Cloud Run serves the local AI endpoint, and Logging's App
# Hub dimensions (TestLoggingAppHub*, #2096), which need App Hub, run in run.
# BigQuery Studio's screens that keep their assets in Dataform (notebooks,
# pipelines, data preparations, the data canvas: #2094, #2105) need Dataform
# beside BigQuery, which the emulators shard's instance does not serve and
# the run instance does: their tests are named TestDataformBigQueryStudio*,
# so TestDataform* runs them in crossservice (main run 45422957668 skipped
# six named TestBigQueryStudio* in emulators, which failed the step).
# The run shard's instance draws all of those screens, and the crossservice
# shard brings up the same instance (compat_shard), so the run instance's
# browser tests are split between them: the Cloud Run screens' (TestCloudRun*,
# whose Artifact Registry tabs need the vulnerability scanner only the run
# shard prefetches) in run, and the rest of COMPAT_BROWSER_RUN_SHARD_TESTS
# (COMPAT_BROWSER_CROSSSERVICE_SHARD_TESTS) in crossservice. The run shard's
# 104 took 1,347 s and 1,690 s in main runs 45171873407 and 45147981577, and
# passed the step's 30m in 45202563361 with no test hung (its job took 71
# and 83 of its 90 minutes; crossservice's, with no browser step, 44 to 56):
# the Cloud Run screens' 38 took 657 s and 765 s of them, the other 66 690 s
# and 925 s.
# Landing 168's Compute Engine and VPC consoles (#2139, #2140, #2160,
# #2180, #2181): VM instances with A1 and Shielded VM settings, IPv6-only
# subnets, Shared VPC, Cloud Router and NAT, Private Service Connect,
# Serverless VPC Access, firewall rule logs, load balancer Edit, Cloud
# Armor, Cloud CDN, IAP, Certificate Manager, network security and Secure
# Web Proxy. Every screen is drawn only where Compute Engine is served,
# which the storage shard's instance is not, so main run 45422957668 skipped
# all 43 there, which failed the step. The served shard's browser step
# already takes 18 of its 20 minutes with the Kubernetes Engine pages, and
# computevms's compat suite most of its job, so they run in vpcvms, the
# served shard's instance again (COMPAT_BROWSER_VPCVMS_TEST_NAMES).
COMPAT_BROWSER_SHARDS="storage served vpcvms run crossservice emulators memorystore sql localai managedkafka remotehosts"
COMPAT_BROWSER_VPCVMS_TEST_NAMES="ComputeA1Screens ComputeA1ScreensMeetWCAG
  ComputeGroupWorkloadPolicyThroughTheBrowser
  ShieldedVMConsole2181 ShieldedVMConsole2181MeetsWCAG
  IPv6OnlyFormsMeetWCAG2140 IPv6OnlySubnetAndInstanceThroughTheBrowser2140
  IPv6LoadBalancerFrontendMeetsWCAG2140 IPv6LoadBalancerFrontendThroughTheBrowser2140
  CreateInstanceInServiceProjectMeetsWCAG2140 CreateInstanceOnSharedSubnetThroughTheBrowser2140
  SharedVPCIndividualSubnetsThroughTheBrowser2140 SharedVPCShareSubnetsMeetsWCAG2140
  PrivateServiceConnectAndSharedVPCMeetWCAG2140 PrivateServiceConnectAndSharedVPCThroughTheBrowser2140
  PSCEndpointGlobalAccessThroughTheBrowser2140d
  CloudRouterAndNATMeetWCAG2140 CloudRouterAndNATThroughTheBrowser
  RouterNamedSetsThroughTheBrowser2140d RouterRoutePoliciesAndNamedSetsMeetWCAG2140d
  PrivateNATMeetsWCAG2140 PrivateNATThroughTheBrowser2140
  ServerlessVPCAccessMeetsWCAG2140 ServerlessVPCAccessThroughTheBrowser2140
  CloudDNSMeetsWCAG2350 CloudDNSThroughTheBrowser2350 CloudDNSPoliciesThroughTheBrowser2350
  CloudDNSRound3ThroughTheBrowser2350 CloudDNSRound3MeetsWCAG2350
  ServiceDirectoryMeetsWCAG2357 ServiceDirectoryThroughTheBrowser2357 ServiceDirectoryRegistrationsThroughTheBrowser2357
  ServiceDirectoryQuotasThroughTheBrowser2357
  FirewallRuleLogsThroughTheBrowser
  LoadBalancerEditThroughTheBrowser2160 CloudArmorThroughTheBrowser2160 CloudArmorRound3ThroughTheBrowser2160
  CloudCDNThroughTheBrowser2160 IAPThroughTheBrowser2160 IAPTCPThroughTheBrowser2160 IAPBrowserSignIn2160
  IAPAttributePropagationThroughTheBrowser1868
  CertificateManagerThroughTheBrowser2160 CertificateManagerEditsThroughTheBrowser2160
  TrustConfigsAndClientAuthenticationThroughTheBrowser2160 MutualTLSPagesMeetWCAG2160
  AddressGroupsThroughTheBrowser2160 OrganizationAddressGroupsThroughTheBrowser2160
  BackendAuthenticationThroughTheBrowser2160 CustomAuthorizationPolicyThroughTheBrowser2160
  NetworkSecurityRound4MeetsWCAG2160 RoutingRuleMapsThroughTheBrowser2160
  SecureWebProxyThroughTheBrowser2160 SecureWebProxyMeetsWCAG2160
  FirewallPoliciesThroughTheBrowser2359 FirewallPolicyFQDNsThroughTheBrowser2561
  PacketMirroringThroughTheBrowser2562
  VPNAndInterconnectThroughTheBrowser2383 VPNAndInterconnectMeetWCAG2383 OnPremSitesThroughTheBrowser2383
  BGPSessionRoutesThroughTheBrowser2412 BGPSessionRoutesMeetWCAG2412
  InterconnectSiteThroughTheBrowser2383
  NCCThroughTheBrowser2400 NCCMeetsWCAG2400
  HAVPNOverInterconnectThroughTheBrowser2450 HAVPNOverInterconnectMeetWCAG2450
  HAVPNOverInterconnectWizardThroughTheBrowser2465 HAVPNOverInterconnectWizardMeetsWCAG2465"
COMPAT_BROWSER_VPCVMS_SHARD_TESTS="^Test($(echo "$COMPAT_BROWSER_VPCVMS_TEST_NAMES" | tr -s ' \n' '||' | sed 's/^|//; s/|$//'))\$"
# Compute Engine's regional disks, disk performance, keys and snapshot
# schedules, instance schedules and group workload policies (#2206) need
# Compute Engine, which served serves.
# Kubernetes Engine's private clusters, authorized networks and
# LoadBalancer Services (#2365) make their clusters through the pages
# and read them back through GKE, which only served's browser step
# exports: named GKE*ThroughTheBrowser2365, not GKEServed*, they fell to
# the storage shard's "the rest", skipped there without GKE, and the
# skip failed the part (PR #2456's run 47148810910, storage 2, 4, 11).
COMPAT_BROWSER_SERVED_SHARD_TESTS='^Test(GKEServed|GKE(PrivateCluster|AuthorizedNetworks|LoadBalancerService)ThroughTheBrowser2365|KubernetesEnginePages|VPCNetwork|ComputeEngine|ComputePermissions|TraceExplorer|LoadBalancing|Filestore|ComputeDiskPerformance|ComputeInstanceSchedules|ComputeRegionalDisks)'
COMPAT_BROWSER_SERVED_ONLY_TESTS='^Test(GKEServed|GKE(PrivateCluster|AuthorizedNetworks|LoadBalancerService)ThroughTheBrowser2365|VPCNetwork|ComputeEngine|ComputePermissions|TraceExplorer|LoadBalancing|Filestore|ComputeDiskPerformance|ComputeInstanceSchedules|ComputeRegionalDisks)'
COMPAT_BROWSER_RUN_SHARD_TESTS='^Test(AgentPlatformMonitoring|KMS|CloudRun|CloudBuild|LoggingAdmin|LoggingConsole|LoggingAppHub|SecretManager|Eventarc|DocumentAI|Speech|StoragePicker|Workflows|ModelRegistry|Dataform|Colab|VertexAIPipeline|VertexAIMetadata|VertexAITraining|VertexAIDatasets|VectorSearch|Workbench|AppHub|DeveloperConnect)'
COMPAT_BROWSER_CROSSSERVICE_SHARD_TESTS='^Test(KMS|CloudBuild|LoggingAdmin|LoggingConsole|LoggingAppHub|SecretManager|Eventarc|DocumentAI|Speech|StoragePicker|Workflows|ModelRegistry|Dataform|Colab|VertexAIPipeline|VertexAIMetadata|VertexAITraining|VertexAIDatasets|VectorSearch|Workbench|AppHub|DeveloperConnect)'
COMPAT_BROWSER_EMULATORS_SHARD_TESTS='^Test(BigQuery|Firestore|Datastore|Bigtable|Spanner)'
# Create an image from a Cloud Storage file (#2139) browses a bucket of
# this instance's Cloud Storage from Compute Engine's Create an image: the
# memorystore shard's instance serves both (main run 45422957668 skipped
# both its tests in storage, which serves no Compute Engine). Valkey's
# pages (TestValkeySelfServiceApplyThroughThePage2458) are Memorystore's
# too, and storage serves no Memorystore.
COMPAT_BROWSER_MEMORYSTORE_SHARD_TESTS='^Test(Memorystore|Valkey|CreateImageFromCloudStorageFile)'
# Private Service Connect's Connection Policies with Cloud SQL's create
# page (TestConnectionPoliciesThroughTheBrowser, #2141) need Cloud SQL and
# Compute Engine on one instance: the sql shard's (main run 45102950103
# skipped it in storage, which serves neither).
# AlloyDB's pages (TestAlloyDB*, #2191) need AlloyDB, and its exports and
# imports Cloud Storage beside it, which only the sql shard's instance
# serves.
# Database Migration Service's pages (TestDataMigration*, #2252) need its
# Cloud SQL and AlloyDB destinations: the sql shard's.
COMPAT_BROWSER_SQL_SHARD_TESTS='^Test(CloudSQL|BackupDR|PrivateCAKMS|ConnectionPolicies|AlloyDB|DataMigration)'
# The Studio's local models (#1396) and the Embeddings page's image (#1454),
# audio and Cloud Storage objects (#1651) and its scanned PDF read with
# document_ocr (#1733) need a -tags onnx build started with
# -local-ai-embeddings (without it the console has no ai-embed screen and
# the test skips) and EmbeddingGemma 2, which the compat suite's image and
# audio tests download and load first: the localai shard's (#1985). So does
# Speech-to-Text's workspace and playback (#2084), whose transcription needs
# the local models (CLOUDBURROW_TEST_LOCALAI): its TestSpeech name matches
# the run shard's pattern, which skips the localai shard's tests.
COMPAT_BROWSER_LOCALAI_SHARD_TESTS='^Test(AgentPlatformAPIsThroughThePages|StudioManagesLocalModelsAndTestsEmbeddings|EmbeddingsPageEmbedsAnImage|EmbeddingsPageEmbedsAudioAndCloudStorage|EmbeddingsPageReadsAScannedPDFWithOCR|SpeechWorkspaceAndPlaybackThroughThePage)$'
# The nightly spark shard's browser tests (#2234), in
# nightly-sql-ephemeral.yml's spark job, not ci.yml's compat job: the spark
# shard is no COMPAT_SHARDS entry, so it is named in
# COMPAT_BROWSER_NIGHTLY_SHARDS, not COMPAT_BROWSER_SHARDS (which is
# ci.yml's browser step's matrix). Dataproc's pages (TestDataproc*ThroughThePage:
# #2156, #2162, #2186, #2188, #2189), whose batches, sessions and clusters
# run in the pinned apache/spark images (CLOUDBURROW_TEST_SPARK) on the
# Dataproc API, which only that shard serves (main run 45422957668 skipped
# all nine in storage); Dataproc on GKE's among them makes its virtual
# cluster on a Kubernetes Engine cluster, so the shard serves gke too.
# BigQuery Studio's notebook runtime (#2094), which builds its runtime
# image, about 1 GB of IPython, pandas and Google's BigQuery client
# installed with pip, on the first Connect, and Connect to a runtime's over
# the same image, so they run only with CLOUDBURROW_TEST_NOTEBOOK_RUNTIME=1
# (compat_browser_prepare sets it for this shard alone; main runs
# 45047408927 and 45102950103 skipped the first in emulators). And the
# Spark notebook's and its Manage sessions' (#2094, #2156), whose Spark
# Connect session runs in the pinned 1.8 GB apache/spark image on
# Serverless for Apache Spark, beside Dataform, which the shard serves for
# them (main run 45422957668 skipped all three in emulators). Every other
# shard skips them (compat_browser_select): the emulators shard's TestBigQuery*
# names three.
# Dataflow's pages (TestDataflow*Page, #2215), whose jobs run on the pinned
# Flink job server this shard alone serves Dataflow beside, and Dataproc's
# JupyterLab through the Component Gateway (#2198), on a Dataproc cluster.
COMPAT_BROWSER_NIGHTLY_SHARDS="spark"
COMPAT_BROWSER_SPARK_SHARD_TESTS='^Test(BigQueryStudioNotebookRuntimeThroughThePage|BigQueryStudioConnectToARuntimeThroughThePage|BigQuerySparkNotebookManageSessionsThroughThePage|BigQuerySparkNotebookThroughThePage|Dataproc[A-Za-z0-9]*ThroughThePage|DataprocJupyterLabThroughComponentGateway|Dataflow[A-Za-z0-9]*Page)$'
# The remotehosts shard's (#2209, #2259): TestRemoteComputeConsole on
# its instance, whose compute is a stand-in remote host (up --compute), and
# TestByocFirstRunWalkThrough, which needs an instance of its own on this
# machine's Docker, started with CLOUDBURROW_BYOC_FAKES, and two more
# stand-ins as the AWS and Azure VMs: compat_browser_select names it in
# BROWSER_OWN_INSTANCE, which the browser step leaves to
# scripts/remote-compute-shard.sh walkthrough after the suite.
# The walk-through is three tests (ByocFirstRunWalkThrough and the
# ByocWalkThrough* phases), each on an instance of its own, so that none
# runs past what a part may take (docs/ci.md, "No job over 15 minutes").
COMPAT_BROWSER_MANAGEDKAFKA_SHARD_TESTS='^TestManagedKafka(Connect|CMEKAndMTLS|SchemaRegistry)?ThroughThePage$'
COMPAT_BROWSER_REMOTEHOSTS_SHARD_TESTS='^Test(RemoteComputeConsole(GPUs2209)?|ByocFirstRunWalkThrough|ByocWalkThrough[A-Za-z]+)$'
COMPAT_BROWSER_REMOTEHOSTS_OWN_INSTANCE_TESTS='^Test(ByocFirstRunWalkThrough|ByocWalkThrough[A-Za-z]+)$'
# Browser tests no shard runs: Functions' Edit, Download and Permissions
# builds a function from source with Google's builder, as the compat
# suite's Functions tests do, so it runs only when asked for
# (CLOUDBURROW_TEST_FUNCTIONS) on amd64 nodes.
# (The walk-through and TestRemoteComputeConsole were listed here too,
# from before the remotehosts shard, #2259, which runs them: listed, they
# skipped there as well, and TestRemoteComputeConsole ran nowhere.)
COMPAT_BROWSER_NEVER_TESTS='^(TestCloudRunFunctionsEditDownloadAndPermissionsThroughThePage)$'

# compat_browser_select <shard>: sets, for that shard's browser step,
#   BROWSER_RUN   its go test -run pattern (every test when empty)
#   BROWSER_SKIP  its go test -skip pattern
#   BROWSER_OWN_INSTANCE  the selected tests that run against an instance
#                 of their own (scripts/remote-compute-shard.sh walkthrough),
#                 not the shard's: the suite skips them too ("" for none)
# and returns 1 for a shard that runs no browser test. Every test the two
# select must pass: ci.yml, verify-local.sh and nightly-sql-ephemeral.yml's
# spark job read both, and
# cmd/cloudburrow's TestBrowserTestsRunWhereTheirScreensAreServed holds
# each test to one shard whose instance draws every screen it needs.
compat_browser_select() {
  BROWSER_RUN="" BROWSER_OWN_INSTANCE=""
  BROWSER_SKIP=$COMPAT_BROWSER_NEVER_TESTS
  # And the remotehosts shard's, which need its stand-in hosts.
  [ "$1" = remotehosts ] || BROWSER_SKIP="$COMPAT_BROWSER_REMOTEHOSTS_SHARD_TESTS|$BROWSER_SKIP"
  # The localai shard's tests are kept out of every other shard: the run
  # shard's pattern (TestSpeech*) names one, whose transcription needs that
  # shard's local models.
  [ "$1" = localai ] || BROWSER_SKIP="$COMPAT_BROWSER_LOCALAI_SHARD_TESTS|$BROWSER_SKIP"
  # And the managedkafka shard's (#2358): only its instance serves Kafka.
  [ "$1" = managedkafka ] || BROWSER_SKIP="$COMPAT_BROWSER_MANAGEDKAFKA_SHARD_TESTS|$BROWSER_SKIP"
  # And the nightly spark shard's: the emulators shard's pattern
  # (TestBigQuery*) names three, and the storage shard's (the rest) the others.
  [ "$1" = spark ] || BROWSER_SKIP="$COMPAT_BROWSER_SPARK_SHARD_TESTS|$BROWSER_SKIP"
  case "$1" in
    # And the run instance's tests the crossservice shard runs.
    run) BROWSER_RUN=$COMPAT_BROWSER_RUN_SHARD_TESTS BROWSER_SKIP="$COMPAT_BROWSER_CROSSSERVICE_SHARD_TESTS|$BROWSER_SKIP" ;;
    crossservice) BROWSER_RUN=$COMPAT_BROWSER_CROSSSERVICE_SHARD_TESTS ;;
    emulators) BROWSER_RUN=$COMPAT_BROWSER_EMULATORS_SHARD_TESTS ;;
    memorystore) BROWSER_RUN=$COMPAT_BROWSER_MEMORYSTORE_SHARD_TESTS ;;
    sql) BROWSER_RUN=$COMPAT_BROWSER_SQL_SHARD_TESTS ;;
    served) BROWSER_RUN=$COMPAT_BROWSER_SERVED_SHARD_TESTS ;;
    vpcvms) BROWSER_RUN=$COMPAT_BROWSER_VPCVMS_SHARD_TESTS ;;
    localai) BROWSER_RUN=$COMPAT_BROWSER_LOCALAI_SHARD_TESTS ;;
    managedkafka) BROWSER_RUN=$COMPAT_BROWSER_MANAGEDKAFKA_SHARD_TESTS ;;
    remotehosts) BROWSER_RUN=$COMPAT_BROWSER_REMOTEHOSTS_SHARD_TESTS BROWSER_OWN_INSTANCE=$COMPAT_BROWSER_REMOTEHOSTS_OWN_INSTANCE_TESTS ;;
    # Nightly (COMPAT_BROWSER_NIGHTLY_SHARDS).
    spark) BROWSER_RUN=$COMPAT_BROWSER_SPARK_SHARD_TESTS ;;
    # The rest of the suite.
    storage) BROWSER_SKIP="$COMPAT_BROWSER_RUN_SHARD_TESTS|$COMPAT_BROWSER_CROSSSERVICE_SHARD_TESTS|$COMPAT_BROWSER_EMULATORS_SHARD_TESTS|$COMPAT_BROWSER_MEMORYSTORE_SHARD_TESTS|$COMPAT_BROWSER_SQL_SHARD_TESTS|$COMPAT_BROWSER_SERVED_ONLY_TESTS|$COMPAT_BROWSER_VPCVMS_SHARD_TESTS|$BROWSER_SKIP" ;;
    *) return 1 ;;
  esac
}

# compat_shard <shard>: sets, for that shard,
#   SERVICES     the instance's --services
#   FIXTURES     an array of the extra `up` flags only its tests read
#   TEST_VARS    the scripts/compat-env.sh --only list
#   SETUP_TESTS  the restart probes' setup tests, space-separated
#   PROBE_TESTS  the restart probes, run after a stop and an up
#   PROBE_VARS   the endpoints the probes read from the restarted instance
# and returns 1 for a shard it does not know. The hooks write to the
# directory named by RUNNER_TEMP, which verify-local.sh sets to its own.
compat_shard() {
  FIXTURES=()
  SETUP_TESTS="" PROBE_TESTS="" PROBE_VARS=""
  # For ci.yml's parts (compat_part_items): PART1_TESTS, the tests beside
  # SETUP_TESTS and PROBE_TESTS that must run in the first part, on the
  # instance that runs the shard's restart probes (the suite tests that
  # write what a probe reads back); PART1_SECONDS, about how long that
  # part's checks that are not tests take (the probes' restarts, the
  # Python and Node.js suites); SHARD_STEPS, steps of the shard's own that
  # are given a part as a test is (remotehosts' stand-in tests).
  # STEP_TESTS, the compat tests those steps run themselves, on an
  # instance they restart or start otherwise, which no part's suite is
  # given (the spark shard's HDFS restart and DOCKER refusal).
  PART1_TESTS="" PART1_SECONDS=0 SHARD_STEPS="" STEP_TESTS=""
  # UP_FLAGS are `up` flags beyond the services and fixtures; COMPAT_RUN,
  # when set, is the -run pattern of the shard's compat suite (all of it
  # when empty), and COMPAT_SKIP its -skip pattern (none when empty).
  UP_FLAGS=()
  COMPAT_RUN="" COMPAT_SKIP=""
  # COMPAT_TIMEOUT is the suite's go test -timeout.
  COMPAT_TIMEOUT=60m
  # The localai shard's switches, unset for every other shard: verify-local.sh
  # runs the shards one after another in one shell.
  unset CLOUDBURROW_TEST_ONNX CLOUDBURROW_TEST_VISION_LABELS CLOUDBURROW_TEST_VISION_DETECT
  unset CLOUDBURROW_TEST_SPARK CLOUDBURROW_TEST_TIMESFM CLOUDBURROW_TEST_GATED_MODEL_FIXTURE
  # What every instance has, whatever its services: the ADC fixture
  # (#346), the instance's own kubeconfig and kind cluster (#346, never
  # the default kubeconfig), the admin API, the metadata server (#303),
  # the console, the admin token (#553), and the CLI and the flags naming
  # this instance, for tests that drive a cloudburrow command, such as
  # `cloudburrow terraform`. A service adds its variable to its shard and
  # nothing else; the tests for the other shards see no variable and
  # skip, the way they do against a developer's instance without it.
  TEST_VARS=CREDENTIALS,KUBECONFIG,CLUSTER,CONTROL,METADATA,CONSOLE,ADMIN_TOKEN,CLI,CLI_ARGS
  case "$1" in
    storage)
      # privateca for the console's Certificate Authority Service page
      # (TestPrivateCAThroughThePage, #1834): PRIVATECA is not exported,
      # so its compat suite stays in served.
      # kms for Cloud Storage's customer-managed keys (#1938), exported as
      # CMEK_KMS only, so the KMS suite stays in served. monitoring for the
      # Metrics explorer (TestMonitoringThroughThePage, #1939), whose browser
      # step alone is given MONITORING; and as PUBSUB_MONITORING for
      # TestMonitoringPubSubChannelAndVerification (#1966), which needs
      # Pub/Sub beside it, so the Monitoring suite stays in served.
      # parametermanager (#2054), whose versions reference this shard's
      # Secret Manager and whose keys are its Cloud KMS.
      SERVICES=storage,pubsub,tasks,secretmanager,scheduler,logging,privateca,kms,monitoring,parametermanager
      # The hooks are the #285 fixtures (two ready.d scripts, the second
      # creating a bucket, and a shutdown.d script checked after stop), and
      # the seed file names tasks and storage.
      # One origin beyond loopback is allowed, so the in-cluster storage
      # server's allowlist is exercised (#677).
      FIXTURES=(--hooks-dir test/compat/testdata/hooks --hook-env RUNNER_TEMP --seed-file test/compat/testdata/seed.json
        --cors-allow-origin https://app.test:8443)
      # Cloud Scheduler (#302); and OpenTofu, so its wrapper tests fail
      # rather than skip where it is installed (#719).
      # Resource Manager v3 and v1 (#298), which every instance serves:
      # TestOneProjectNumberEverywhere (#1211) needs it and Cloud Storage in
      # one instance, so its tests run here.
      # Cloud Logging as TASKS_LOGGING (#1256): only the Cloud Tasks
      # dispatch log test reads it, so the Logging tests run in served.
      # And as STORAGE_LOGGING for TestTerraformLoggingBillingAccount
      # (#2109), which needs OpenTofu and Resource Manager beside it.
      # Service Usage (#1352), always served, with the Terraform and gcloud
      # tests that need Cloud Storage beside it; and the API Keys API
      # (#1915), always served too.
      TEST_VARS+=,STORAGE,CORS_ORIGIN,PUBSUB,TASKS,SECRETS,SCHEDULER,TOFU,RESOURCEMANAGER,SERVICEUSAGE,APIKEYS,STORAGE_BATCH,STORAGE_INSIGHTS,STORAGE_TRANSFER,TASKS_LOGGING,STORAGE_LOGGING,PUBSUB_MONITORING,CMEK_KMS,PARAMETERMANAGER
      # The restart probes' fixtures, left just before stop so no
      # suite-level reset wipes them: Secret Manager (#483), a secret and a
      # version; Cloud Tasks and Cloud Scheduler (#596), a paused queue with
      # a task, and an enabled and a paused job; Cloud Storage (#596),
      # TestStorageAcrossRestart's setup against the in-cluster server
      # through the instance's tunnel.
      SETUP_TESTS="TestSecretManagerRestartSetup TestTasksRestartSetup TestSchedulerRestartSetup TestStorageAcrossRestart"
      PROBE_TESTS="TestSecretManagerAcrossRestart TestTasksAcrossRestart TestSchedulerAcrossRestart TestStorageAcrossRestart"
      PROBE_VARS=CREDENTIALS,SECRETS,TASKS,SCHEDULER,STORAGE
      # The Python and Node.js suites, the logs check and the restarts:
      # about 5 minutes in main run 46104074032; plus about 60 s since the
      # suites run in their box (#2174), whose two images are built from the
      # locks on the part's cold Docker (about 45 s each, less the host
      # venv and npm installs they replace).
      PART1_SECONDS=370 ;;
    served|gke|gkeupgrade|computevms|vpcvms)
      # Cloud Trace (#2118), beside the Cloud Logging its spans' log
      # entries are correlated with.
      SERVICES=kms,logging,privateca,gke,monitoring,compute,trace,filestore,backupdr
      # The Kubernetes Engine API (#1913): its clusters are kind clusters
      # beside the instance's. Service Usage as GKE_SERVICEUSAGE, which
      # `gcloud container clusters create` asks whether
      # container.googleapis.com is enabled, so the Service Usage suite
      # stays in storage. Cloud Monitoring (#1939), in process, beside the
      # Cloud Logging its log-based metrics read.
      # The Compute Engine API's VPC networking (#1936), in process,
      # beside Kubernetes Engine, whose cluster networks it checks.
      # Load balancing round 2 (#2160): Cloud Armor, Cloud CDN and IAP
      # through the local proxy, frontend mutual TLS and authorization
      # policies (Network Security), and Certificate Manager's, IAP's and
      # Network Security's APIs on the Compute Engine port, all under
      # COMPUTE; IAP's browser sign-in and TCP forwarding (gcloud compute
      # start-iap-tunnel and ssh --tunnel-through-iap to a VM) too; Secure
      # Web Proxy (Network Services' gateways, Network Security's gateway
      # security policies, rules and URL lists) through its forward proxy,
      # to loopback origins only.
      # Certificate Authority Service (#1834), in process like KMS.
      # Cloud KMS (#309) and Cloud Logging (#304). Resource Manager's tests
      # run in the storage shard; the Logging folder and organization tests
      # (#1395) make their folder with it, which every instance serves, as
      # LOGGING_RESOURCEMANAGER, so they run here and nowhere else (CI run
      # 38910752877: in storage gcloud had no logging override).
      # Cloud KMS Autokey's folder and project tests (#1568) make their
      # folder with it too.
      # Filestore (#2192), in process: its NFS servers are mounted from
      # Kubernetes Engine clusters' pods (TestGKEFilestore*, gke shard).
      # Backup and DR (#1524) as FILESTORE_BACKUPDR, which protects its
      # instances (TestGKEFilestoreBackupDRRoundTrip), so the Backup and DR
      # suites stay in sql.
      TEST_VARS+=,KMS,LOGGING,LOGGING_RESOURCEMANAGER,PRIVATECA,GKE,GKE_SERVICEUSAGE,MONITORING,COMPUTE,CLOUDDNS,SERVICEDIRECTORY,TRACE,FILESTORE,FILESTORE_BACKUPDR
      if [ "$1" = computevms ]; then
        # The served shard's instance again, for the Compute Engine tests
        # that boot VMs (COMPAT_COMPUTE_VM_TESTS).
        COMPAT_RUN=$COMPAT_COMPUTE_VM_TESTS
        # Cloud Storage as VM_STORAGE for a VM guest's curl of
        # storage.googleapis.com through the shared Google API relay
        # (TestComputeVMGuestCurlsGoogleAPIsByName2689, #2689), which only an
        # instance serving it publishes; under its own name its suite would
        # run here a second time. Main run 49172733506 found that test in no
        # shard: it skipped in this one, which served no Cloud Storage.
        SERVICES+=,storage
        TEST_VARS+=,VM_STORAGE
        # Cloud Workstations (#3374): its API, gateway and CA.
        SERVICES+=,workstations
        TEST_VARS+=,WORKSTATIONS,WORKSTATIONS_CA
        # Compute Engine's encrypted disks across stop and up (#2572):
        # three running VMs with Cloud KMS and customer-supplied disks,
        # one restarted and two terminated as host events, and the
        # console's view of them. The probe reads the console too, which
        # needs a browser session (#3392) minted through the restarted
        # instance's admin API with its own, new admin token.
        # And a plain VM's host tunnels across them (#2679): SSH at its
        # cloudburrowSshAddress and through the console's SSH action, and
        # its port 80 through a forwarding rule.
        SETUP_TESTS="TestComputeReopenRestartSetup2572 TestComputeTunnelsRestartSetup2679"
        PROBE_TESTS="TestComputeReopenAcrossRestart2572 TestComputeTunnelsAcrossRestart2679"
        PROBE_VARS=CREDENTIALS,COMPUTE,KMS,CONSOLE
        # The two restarts of the instance, as gke's (140).
        PART1_SECONDS=140
        # The console's session (#3392), from the restarted instance.
        PROBE_VARS+=,CONTROL,ADMIN_TOKEN
      elif [ "$1" = vpcvms ]; then
        # The served shard's instance again, for the VPC tests that carry
        # VM traffic (COMPAT_VPC_VM_TESTS), and Resource Manager, which every
        # instance serves, for Shared VPC's host and service projects (#2245):
        # COMPAT_RUN keeps its own suite in the storage shard.
        TEST_VARS+=,RESOURCEMANAGER
        COMPAT_RUN=$COMPAT_VPC_VM_TESTS
      elif [ "$1" = gkeupgrade ]; then
        # The served shard's instance again, for Kubernetes Engine's
        # upgrade, rollback and rotation tests (COMPAT_GKE_UPGRADE_TESTS).
        COMPAT_RUN=$COMPAT_GKE_UPGRADE_TESTS
      elif [ "$1" = gke ]; then
        # The served shard's instance again, for the other Kubernetes
        # Engine tests (COMPAT_GKE_TESTS but COMPAT_GKE_UPGRADE_TESTS).
        COMPAT_RUN=$COMPAT_GKE_TESTS
        COMPAT_SKIP=$COMPAT_GKE_UPGRADE_TESTS
        # Kubernetes Engine's logs (#2100): a cluster whose pod writes a
        # line every half second, all of whose lines, those written while
        # the CLI was stopped too, its in-cluster agent ships once.
        SETUP_TESTS="TestGKELogsRestartSetup"
        PROBE_TESTS="TestGKELogsAcrossRestart"
        PROBE_VARS=CREDENTIALS,GKE,LOGGING
        PART1_SECONDS=140
      else
        COMPAT_SKIP="$COMPAT_GKE_TESTS|$COMPAT_COMPUTE_VM_TESTS|$COMPAT_VPC_VM_TESTS"
        # Cloud KMS (#418): a key with ENABLED, DISABLED and
        # DESTROY_SCHEDULED versions and a ciphertext.
        SETUP_TESTS="TestKMSRestartSetup"
        PROBE_TESTS="TestKMSAcrossRestart"
        PROBE_VARS=CREDENTIALS,KMS
        # 100, not 85, since #2621: the first part ran 287 s past its
        # tests' planned seconds (90th percentile), 198 more than the
        # others, and planned 413 s of tests at 26 parts.
        PART1_SECONDS=100
      fi ;;
    run|crossservice)
      # tasks too: TestAPodReachesTheCLIHostedServices (#575) needs Secret
      # Manager and Tasks served to pods, which only Run's cluster has.
      # Storage and Pub/Sub for
      # TestCloudRunRevisionReachesStorageAndPubSubWithNoClientOptions
      # (#576): a revision uses them through the injected variables. KMS,
      # Scheduler and Logging for the revision that calls them at the
      # injected CLOUDBURROW_*_ENDPOINT (#681). BigQuery for the revisions
      # refused by the front in its pod (#874, #902). Cloud SQL for the
      # revision and task that query PostgreSQL, and Cloud SQL for MySQL for
      # the revision that queries MySQL, through a Cloud SQL volume (#1346).
      # Firestore, as RUN_FIRESTORE, for the Eventarc Firestore triggers (#1877).
      # Datastore, as RUN_DATASTORE, for its Datastore mode triggers, and
      # the Kubernetes Engine API, as RUN_GKE, for a GKE destination (#1877;
      # its test makes one Autopilot kind cluster beside the instance's).
      # Workflows (#1986): its workflows call a Cloud Run service with
      # http.post and Cloud Storage and Pub/Sub through connectors.
      # Memorystore, as RUN_MEMORYSTORE_ADMIN, for the Redis instances'
      # direct events (#1997). Cloud Monitoring, as the browser step's
      # MONITORING only, for Cloud Run's request, latency and instance
      # metrics on a service's and a function's Metrics tab (#2049).
      # Dataform (#2105): its invocations run on this shard's BigQuery, its
      # git remotes are Secure Source Manager's (Cloud Run's) and their
      # access tokens Secret Manager's.
      # App Hub (#2110), which discovers this shard's Cloud Run services
      # and jobs, and, with compute as RUN_COMPUTE (#2153), the load
      # balancers in front of its Cloud Run services and VMs.
      # trace (#2118): Cloud Run's request spans, exported by Knative's
      # queue-proxy to Cloud Trace, read back as RUN_TRACE.
      # The Data Lineage API (#2783), served with BigQuery, as DATALINEAGE:
      # its suite and Dataform's OpenLineage events.
      SERVICES=run,secretmanager,tasks,storage,pubsub,firestore,datastore,gke,memorystore,kms,scheduler,logging,bigquery,cloudsql,cloudsql-mysql,workflows,monitoring,dataform,apphub,trace,compute
      # Cloud Run (#336). For the revisions that reach Storage and Pub/Sub
      # with no client options (#576) and call KMS, Scheduler and Logging
      # (#681), the RUN_* names, so those suites do not run a second time
      # here. BigQuery for the revision that is refused by the validating
      # front at its injected CLOUDBURROW_BIGQUERY_ENDPOINT (#874, #902), as
      # RUN_BIGQUERY, with the one project its emulator serves.
      # PREDICTION, the local AI endpoint for the custom prediction
      # containers (#1193), is the scale shard's (#1821).
      # RUN_SQLADMIN: the Cloud SQL volume tests (#1346), without the
      # Cloud SQL suite, which the sql shard runs; RUN_MYSQL and
      # MYSQL_PASSWORD for the MySQL one, which logs in as the cloudburrow
      # user (#1568); CLOUDSQL_PASSWORD, the PostgreSQL cloudburrow user's
      # (#2208).
      # --cloudbuild-host-steps (#1382): Cloud Build's arbitrary steps run
      # only with it (ADR-0004), so TestCloudBuildArbitraryStepsFilterAndRetry
      # and TestGcloudBuildsStepsAndList run here; the refusal without it is
      # TestCloudBuildHostStepsOff, which skips on this instance.
      # --appengine-url (#1506): Cloud Tasks and Cloud Scheduler deliver App
      # Engine targets to the stand-in app TestTasksAppEngineDelivery and
      # TestSchedulerAppEngineDelivery (with RUN_SCHEDULER) serve there, as
      # APPENGINE_URL; the 404s without it are the storage shard's (#1568).
      # The tests that need Cloud KMS, Cloud Storage or Pub/Sub beside
      # Secret Manager or Cloud Run read RUN_KMS, RUN_STORAGE and RUN_PUBSUB
      # (#1568): the customer-managed and regional secrets, Terraform's data
      # sources, Cloud Storage volumes and Pub/Sub build triggers.
      # RUN_APIKEYS: the API Keys API (#1915), for the key a Cloud Build
      # webhook trigger's URL carries.
      FIXTURES=(--cloudbuild-host-steps --appengine-url http://127.0.0.1:18506)
      # Artifact Registry's cleanup policies run every minute rather than
      # Google's "approximately one day" (#1897): `up` reads the variable,
      # and TestArtifactRegistryCleanupPolicies, which skips without one
      # of 2m or less, reads the same, so it runs here.
      export CLOUDBURROW_ARTIFACT_REGISTRY_CLEANUP_INTERVAL=1m
      # RUN_LOCALAI (#1972): the local Vertex AI endpoint Cloud Run starts
      # without a model, for the Document AI and Speech-to-Text
      # customer-managed key tests (with RUN_KMS); LOCALAI, which the
      # generation tests read, is not exported, so they still skip.
      # RUN_MONITORING (#2214): Vertex AI Model Monitoring's alerts, read
      # through this instance's Cloud Monitoring (the Monitoring suite keeps
      # to served).
      TEST_VARS+=,RUN,SECRETS,TASKS,RUN_STORAGE,RUN_PUBSUB,RUN_FIRESTORE,RUN_DATASTORE,RUN_GKE,RUN_MEMORYSTORE_ADMIN,RUN_KMS,RUN_LOCALAI,RUN_SCHEDULER,RUN_LOGGING,RUN_BIGQUERY,RUN_SQLADMIN,RUN_RESOURCEMANAGER,RUN_SERVICEUSAGE,RUN_APIKEYS,RUN_MYSQL,MYSQL_PASSWORD,CLOUDSQL_PASSWORD,BIGQUERY_PROJECT,APPENGINE_URL,WORKFLOWS,DATAFORM,DATALINEAGE,APPHUB,RUN_TRACE,RUN_COMPUTE,RUN_MONITORING
      # The Cloud SQL connector listener when --cloudsql-connector moved it
      # (empty, so unset, in CI): never another instance's 3307 (#3031).
      TEST_VARS+=,CLOUDSQL_CONNECTOR
      if [ "$1" = crossservice ]; then
        # The run shard's instance again, for COMPAT_CROSSSERVICE_TESTS only, with
        # the plain names of the services they read: COMPAT_RUN keeps every
        # other suite those names would select to its own shard.
        TEST_VARS+=,STORAGE,STORAGE_BATCH,STORAGE_INSIGHTS,STORAGE_TRANSFER,PUBSUB,BIGQUERY,FIRESTORE,SERVICEUSAGE,KMS,LOGGING,RESOURCEMANAGER,MONITORING,COMPUTE,ANALYTICSHUB,DATATRANSFER
        COMPAT_RUN=$COMPAT_CROSSSERVICE_TESTS
      else
        COMPAT_SKIP=$COMPAT_CROSSSERVICE_TESTS
        # Workflows (#1996): an execution waiting on a callback when the
        # instance stops carries on after it starts again.
        # The metadata server's address across the restart (#2687): two
        # worker pools whose pods ask 169.254.169.254 as the restarted
        # node starts them (one through Cloud Storage FUSE's mounter); no
        # packet for the address may reach the egress block.
        SETUP_TESTS="TestWorkflowsRestartSetup TestMetadataRedirectRestartSetup2687"
        PROBE_TESTS="TestWorkflowsAcrossRestart TestMetadataRedirectAcrossRestart2687"
        PROBE_VARS=CREDENTIALS,WORKFLOWS,RUN_STORAGE
        # 330, not 190, since #2621: the first part ran 534 s past its
        # tests' planned seconds (90th percentile; 13.8 minutes in main
        # run 47680580110), 312 more than the others.
        PART1_SECONDS=330
      fi ;;
    scale)
      # The tests that take minutes each (#1821), split from run: Cloud
      # Run's CPU, automatic and manual scaling and instance splits, through
      # the SDK, gcloud and Terraform; the custom prediction containers, on
      # Cloud Run, with PREDICTION, the local AI endpoint Cloud Run starts
      # for PredictionService (#1193); and Secret Manager's 2,000 versions
      # (#1596). Cloud Run as SCALE_RUN and Secret Manager as SCALE_SECRETS,
      # which only these tests read, so neither suite runs a second time
      # here; RUN_RESOURCEMANAGER and RUN_SERVICEUSAGE for gcloud's
      # overrides, as in run. storage as RUN_STORAGE for the Model
      # Registry's artifacts (#1940: TestModelRegistryDeploysACustomContainer,
      # TestModelRegistryExportsTheImageToArtifactRegistry,
      # TestPythonAIPlatformUploadAndDeploy); STORAGE is not exported, so
      # the storage suite does not run here.
      SERVICES=run,secretmanager,storage
      TEST_VARS+=,SCALE_RUN,SCALE_SECRETS,PREDICTION,RUN_STORAGE,RUN_RESOURCEMANAGER,RUN_SERVICEUSAGE ;;
    remotehosts)
      # Remote compute (#2209, #2259): the instance's Docker is a stand-in
      # remote host (scripts/remote-compute-shard.sh hosts starts it and
      # exports CLOUDBURROW_TEST_REMOTE_HOST, after the stand-in tests of
      # internal/remotecompute and cmd/cloudburrow), with the default
      # services, which TestRemoteComputeServesTheDefaultServices drives
      # with Google's Go clients; only the TestRemoteCompute* tests run
      # here, as the other suites ran on local compute in their shards.
      SERVICES=storage,pubsub,tasks,run,secretmanager
      UP_FLAGS=(--compute "${CLOUDBURROW_TEST_REMOTE_HOST:-}")
      COMPAT_RUN='^TestRemoteCompute'
      TEST_VARS+=,STORAGE,PUBSUB,TASKS,RUN,SECRETS
      # The stand-in tests of internal/remotecompute and cmd/cloudburrow
      # (scripts/remote-compute-shard.sh standin-tests, from the
      # remotehosts-binaries job's compiled tests since #2309) get a part
      # of their own as a test would.
      SHARD_STEPS=standin ;;
    acceptance)
      # The acceptance workflow uploads, publishes and runs a Cloud Run
      # worker; test/k8s needs the cluster and Knative.
      SERVICES=storage,pubsub,run ;;
    iam)
      # IAM enforcement (#1879): every TestIAMEnforcement* test, against
      # an instance that enforces, and nothing else, so the shard is a few
      # minutes; the other suites ran with enforcement off in their shards.
      # BigQuery for BigQuery sharing's (Analytics Hub, #1989) and for the
      # Pub/Sub BigQuery subscriptions' writer roles (#1998), with the one
      # project its emulator serves.
      # Cloud Scheduler and Workflows since the fourth round; Cloud
      # Logging, Cloud Monitoring, Memorystore and the Cloud SQL Admin API
      # since the fifth; Certificate Authority Service, Kubernetes Engine
      # (no cluster is made), Compute Engine, API Keys and Service Usage
      # since the seventh; the local AI endpoint (Vertex AI, Document AI,
      # Speech-to-Text, Translation), which Cloud Run starts with no
      # model, since the eighth; Firestore, Spanner and Bigtable, whose
      # fronts check each call, since the ninth; the Datastore API since
      # the tenth; the BigQuery Data Transfer Service, Backup and DR and the Cloud
      # Storage companion APIs since the twelfth; Parameter Manager for its
      # renders as the parameter's identity (#2054); the Firebase Rules API,
      # served with Firestore, whose releases govern client SDK calls,
      # which IAM does not (#2048); App Hub, whose methods are checked
      # (#2110); Dataform, whose strict act-as mode checks actAs on a
      # repository's service account (#2173); Managed Service for Apache
      # Kafka, whose methods and schema registry are checked (#2358 round
      # 6; no cluster is made); AlloyDB, whose service agent calls the
      # Agent Platform and BigQuery (#3432; its PostgreSQL 18 images are the
      # alloydb-images job's).
      SERVICES=storage,pubsub,tasks,secretmanager,kms,run,bigquery,scheduler,workflows,logging,monitoring,memorystore,cloudsql,privateca,gke,compute,firestore,datastore,spanner,bigtable,backupdr,parametermanager,apphub,dataform,managedkafka,alloydb
      TEST_VARS+=,MANAGEDKAFKA,STORAGE,PUBSUB,TASKS,SECRETS,KMS,RUN,RESOURCEMANAGER,ANALYTICSHUB,BIGQUERY,BIGQUERY_PROJECT,SCHEDULER,WORKFLOWS,LOGGING,MONITORING,MEMORYSTORE_ADMIN,SQLADMIN,PRIVATECA,GKE,COMPUTE,SERVICEDIRECTORY,APIKEYS,SERVICEUSAGE,LOCALAI,FIRESTORE,DATASTORE,SPANNER,BIGTABLE,DATATRANSFER,BACKUPDR,STORAGE_BATCH,STORAGE_INSIGHTS,STORAGE_TRANSFER,IAM_ENFORCEMENT,PARAMETERMANAGER,FIREBASERULES,APPHUB,DATAFORM,PREDICTION,CLOUDSQL_CONNECTOR,ALLOYDB,ALLOYDB_CONNECTOR
      UP_FLAGS=(--iam-enforcement=on)
      # And Workload Identity Federation's federated principal reading a
      # bucket, refused until it is granted (#1941), and Workforce Identity
      # Federation's (#2056), its SAML exchange read through Cloud Storage
      # and its pools' own IAM policies (#2065), and SCIM-provisioned users and
      # groups read through Cloud Storage (#2068), which need enforcement.
      # And Cloud Asset's analysis of every asset type with an allow policy
      # (#2112): BigQuery, Spanner, Bigtable, Cloud KMS, Compute Engine and
      # Resource Manager's tags on one instance, which only this shard serves
      # together.
      # And a VM's access scopes, which limit its service account's tokens
      # only where IAM is enforced (#2179, #2245).
      COMPAT_RUN='^Test(IAMEnforcement|VMAccessScopesLimitTokens2179$|WorkloadIdentityFederationStorage$|WorkforceIdentityFederationStorage$|WorkforceIdentityFederationSAML$|WorkforcePoolIAMPolicy$|WorkforceScimProvisioning$|CloudAssetAnalyzeIamPolicyEveryAssetType$)'
      # And a step of its own (#2393), given a part as a test is: Spanner
      # and Bigtable each on an instance that serves it alone, with
      # enforcement on, where their fronts were once never given the
      # host's evaluator (this instance always serves Cloud Storage, so it
      # could not see that). ci.yml's step starts each instance and runs
      # its test, which skips on this one, so the suite is not given them.
      SHARD_STEPS=alone
      STEP_TESTS="TestIAMEnforcementSpannerAlone2393 TestIAMEnforcementBigtableAlone2393" ;;
    spark|dataflow)
      # BigQuery's stored procedures for Apache Spark (#2104), nightly only
      # (nightly-sql-ephemeral.yml's spark job), not one of ci.yml's
      # COMPAT_SHARDS: spark-submit runs in the pinned apache/spark images
      # (one per Spark of the runtime versions) with Google's BigQuery
      # connector from Maven Central. Cloud Storage for the procedures'
      # files, Cloud Logging for their output, Cloud Run for the Artifact
      # Registry a container_image is read from, and Resource Manager and
      # the metadata server for the invoker's minted tokens, and Cloud KMS
      # for a procedure's customer-managed key. And Serverless for Apache
      # Spark (#2156), the Dataproc API's batches and Spark Connect
      # sessions, which run on the same Spark runner. And Dataflow (#2215),
      # whose Beam pipelines run on the pinned Flink job server in Docker,
      # reading and writing Cloud Storage, Pub/Sub and BigQuery, and the
      # Datastore, Bigtable and Spanner emulators; its Flex Templates' images
      # are in Cloud Run's Artifact Registry.
      SERVICES=bigquery,storage,logging,run,kms,dataproc,pubsub,dataflow,datastore,bigtable,spanner
      # And, for the shard's browser tests (#2234), Dataform, which BigQuery
      # Studio's notebooks are, and Kubernetes Engine, whose cluster Dataproc
      # on GKE's page and its virtual cluster's compat test
      # (TestDataprocOnGKE, as GKE, #2245) run on.
      [ "$1" = dataflow ] || SERVICES+=,dataform,gke
      # --allow-unconfined-containers (#2162): the Dataproc DOCKER component's
      # rootless daemons run unconfined, so only with it; TestDataprocDockerComponent
      # runs here, and TestDataprocDockerComponentOff, the refusal without
      # it, skips on this instance (it runs on any instance without the flag).
      FIXTURES=(--allow-unconfined-containers)
      TEST_VARS+=,BIGQUERY,BIGQUERY_STORAGE,BIGQUERY_PROJECT,BIGQUERY_RESOURCEMANAGER,RESOURCEMANAGER,STORAGE,LOGGING,RUN,KMS,GCLOUD,DATAPROC,PUBSUB,DATAFLOW,DATASTORE,BIGTABLE,SPANNER
      # And Workbench's JupyterLab plugins with Dataproc served (#2198):
      # TestWorkbenchJupyterLabBearerAndIdentity lists the clusters through
      # the page here; the run shard, without Dataproc, runs it for the
      # local refusal. Workbench is on the Vertex AI port (PREDICTION),
      # which Cloud Run starts.
      TEST_VARS+=,PREDICTION
      # And, for the JDBC templates' sources (TestDataflowProvidedJdbcToBigQuery,
      # #2215, and TestDataflowProvidedFlexModules, #2255), Cloud SQL for
      # PostgreSQL and for MySQL on a VPC_PEERING range of Compute Engine's
      # default network; without them they skipped, which the nightly's
      # must-pass check refuses (#2276).
      if [ "$1" = dataflow ]; then
        SERVICES+=,cloudsql,cloudsql-mysql,compute
        TEST_VARS+=,CLOUDSQL,CLOUDSQL_PASSWORD,MYSQL,MYSQL_PASSWORD,SQLADMIN,CLOUDSQL_CONNECTOR,COMPUTE
        # And AlloyDB (#2448): Google's Iceberg_To_AlloyDB_Yaml writes to
        # an instance's private IP on the job's network
        # (TestDataflowProvidedIcebergToAlloyDBYaml).
        SERVICES+=,alloydb
        TEST_VARS+=,ALLOYDB,ALLOYDB_CONNECTOR
      fi
      [ "$1" = dataflow ] || TEST_VARS+=,GKE
      # And Memorystore for Redis on the dataflow shard (#2266): Google's
      # Pub/Sub to Redis template writes to an instance authorized on the
      # job's network (TestDataflowProvidedPubSubToRedis), whose server runs
      # in the instance's cluster.
      # And Compute Engine's VMs (#2266): Google's Kafka templates read and
      # write a broker on a VM of the job's network, at its internal IP
      # (TestDataflowProvidedKafkaToBigQuery and the other Kafka tests).
      # compute and COMPUTE are already the shard's, for Cloud SQL's network
      # above: `up` refuses a service listed twice ("services: listed more
      # than once"), so the shard did not start.
      if [ "$1" = dataflow ]; then
        SERVICES+=,memorystore
        TEST_VARS+=,MEMORYSTORE_ADMIN,MEMORYSTORE_PROJECT
      fi
      # And Firestore on the dataflow shard (#2256): Google's Firestore to
      # Firestore template copies a Native mode database's documents, and
      # finds its collection groups with a Datastore `__kind__` query
      # (TestDataflowProvidedFirestoreToFirestore).
      # And Firestore with MongoDB compatibility (#2266): Google's MongoDB
      # templates read and write a database at its UID.LOCATION.firestore.goog
      # host (TestDataflowProvidedMongoDBToBigQuery and the other MongoDB
      # tests), its endpoint's CA for the tests' own client.
      if [ "$1" = dataflow ]; then
        SERVICES+=,firestore
        TEST_VARS+=,FIRESTORE,FIRESTORE_MONGODB,FIRESTORE_MONGODB_CA
      fi
      # And Secret Manager on the dataflow shard (#2266 round 4): Google's
      # Kafka templates read their TLS and SASL_SCRAM_512 passwords from it,
      # at its Google host through the job's relay
      # (TestDataflowProvidedKafkaToBigQuerySecure).
      if [ "$1" = dataflow ]; then
        SERVICES+=,secretmanager
        TEST_VARS+=,SECRETS
      fi
      # And Managed Service for Apache Kafka on the dataflow shard (#2266
      # round 6): Google's Kafka templates read a cluster connected to the
      # job's network's subnet, at its bootstrap address, with application
      # default credentials (TestDataflowProvidedManagedKafkaToBigQuery);
      # its brokers' CA for the test's own producer.
      if [ "$1" = dataflow ]; then
        SERVICES+=,managedkafka
        TEST_VARS+=,MANAGEDKAFKA,MANAGEDKAFKA_BROKERS,MANAGEDKAFKA_CA
      fi
      export CLOUDBURROW_TEST_SPARK=1
      # The dataflow shard (#2215), nightly-sql-ephemeral.yml's dataflow job,
      # is the same instance for the Dataflow tests alone: together they
      # took the spark shard past its 150m (nightly run 45680880225, 4,319 s
      # of Dataflow and 4,475 s of the rest when go test's alarm stopped
      # TestDataprocHDFS, with the HDFS and YARN tests, GcloudDataproc and
      # the Workbench test never run).
      if [ "$1" = dataflow ]; then
        COMPAT_RUN=$COMPAT_DATAFLOW_TESTS
        COMPAT_TIMEOUT=120m
      else
        COMPAT_RUN=$COMPAT_SPARK_TESTS
        COMPAT_TIMEOUT=150m
        # The nightly spark job's two steps of its own (#2188, #2162), each
        # given a part as a test is: a Dataproc cluster's HDFS across the
        # instance's stop and up, and the DOCKER component's refusal on the
        # instance started without --allow-unconfined-containers. Their
        # tests skip in the suite, so it is not given them.
        SHARD_STEPS="hdfsrestart dockeroff"
        STEP_TESTS="TestDataprocHDFSRestartSetup TestDataprocHDFSAcrossRestart TestDataprocDockerComponentOff"
      fi ;;
    localai|localaispeech)
      # The local AI tests (#1985): BigQuery and Cloud Storage for the AI
      # and ML functions' tables and object tables, Resource Manager (every
      # instance serves it) for the roles they grant the connection's
      # service account. COMPAT_RUN keeps the shard to the local AI tests.
      SERVICES=bigquery,storage
      TEST_VARS+=,LOCALAI,EMBEDDINGS,BIGQUERY,BIGQUERY_PROJECT,BIGQUERY_RESOURCEMANAGER,RESOURCEMANAGER,STORAGE
      UP_FLAGS=(--local-ai-model "${CLOUDBURROW_LOCALAI_MODEL-}" --local-ai-embeddings)
      # The switches compat-env.sh has no source for: the instance is an
      # onnx build (TestBigQueryMLImportedONNXModel), and may fetch
      # MediaPipe's pinned classifier and detectors (32.6 MB) to annotate
      # images.
      export CLOUDBURROW_TEST_ONNX=1 CLOUDBURROW_TEST_VISION_LABELS=1 CLOUDBURROW_TEST_VISION_DETECT=1
      COMPAT_RUN=$COMPAT_LOCALAI_TESTS
      # The transcription tests run in localaispeech, on the same
      # instance (COMPAT_LOCALAI_SPEECH_TESTS).
      if [ "$1" = localaispeech ]; then COMPAT_RUN=$COMPAT_LOCALAI_SPEECH_TESTS; else COMPAT_SKIP=$COMPAT_LOCALAI_SPEECH_TESTS; fi
      # The browser tests read EmbeddingGemma 2 from the state directory,
      # which TestEmbedContentEmbedsImagesThroughThePredictionClient
      # downloads when the models cache has none (compat_browser_prepare
      # loads it): all in the first part.
      [ "$1" = localaispeech ] || PART1_TESTS="TestEmbedContentEmbedsImagesThroughThePredictionClient TestStudioManagesLocalModelsAndTestsEmbeddings TestEmbeddingsPageEmbedsAnImage TestEmbeddingsPageEmbedsAudioAndCloudStorage TestEmbeddingsPageReadsAScannedPDFWithOCR TestSpeechWorkspaceAndPlaybackThroughThePage"
      # 1,327 s of tests on an 8-CPU Docker Desktop VM with an Apple M-series
      # host (2026-11-20), generation and whisper.cpp on the CPU: the
      # runner's four vCPUs are slower, so twice the other shards' 60m.
      COMPAT_TIMEOUT=120m ;;
    alloydbai)
      # AlloyDB AI's Agent Platform models (#2287): AlloyDB, whose model
      # gateway answers a Vertex AI URL from the local endpoint, the
      # localai shard's local models on that endpoint (an onnx build, as
      # in localai), and Cloud Monitoring as SQL_MONITORING for the
      # node/mlintegration series. And Cloud SQL for PostgreSQL and MySQL
      # (#2454), their Admin API and connector, for MySQL's mysql.ml_embedding
      # against the same local endpoint; PREDICTION, the same endpoint, so
      # gcloud-setup's aiplatform override is checked against the harness's
      # (#2454: it names the local endpoint whenever it is served). The
      # connector listens at the default 3307, as in the sql shard; a local
      # run with --cloudsql-connector elsewhere passes CLOUDSQL_CONNECTOR
      # (#3031).
      SERVICES=alloydb,monitoring,cloudsql,cloudsql-mysql
      TEST_VARS+=,LOCALAI,EMBEDDINGS,PREDICTION,ALLOYDB,ALLOYDB_CONNECTOR,ALLOYDB_TLS,ALLOYDB_CA,ALLOYDB_OMNI_RELAY,ALLOYDB_OMNI_KEYS,SQL_MONITORING,MYSQL,MYSQL_PASSWORD,CLOUDSQL,CLOUDSQL_PASSWORD,SQLADMIN,CLOUDSQL_CONNECTOR
      UP_FLAGS=(--local-ai-model "${CLOUDBURROW_LOCALAI_MODEL-}" --local-ai-embeddings)
      COMPAT_RUN=$COMPAT_ALLOYDB_AI_TESTS
      COMPAT_TIMEOUT=30m ;;
    managedkafka)
      # Managed Service for Apache Kafka (#2358, COMPAT_MANAGED_KAFKA_TESTS):
      # its API, the brokers' SASL_SSL front and its CA, and Terraform;
      # Pub/Sub and Cloud Storage for Managed Kafka Connect's connectors,
      # Resource Manager for the IAM accounts ACLs name and for Cloud Asset
      # Inventory's clusters (TestManagedKafkaAssetInventory, #2366). Round 3: Cloud KMS
      # for customer-managed keys, Certificate Authority Service for mTLS's
      # CA pools, BigQuery for the BigQuery Sink connector, and the mTLS
      # listener (MANAGEDKAFKA_MTLS); COMPAT_RUN keeps their own suites out.
      # Round 4: Cloud SQL for PostgreSQL, its Admin API and connector, for
      # the Cloud SQL for PostgreSQL Source (Debezium).
      # Round 5: Compute Engine (and its Cloud DNS) for a cluster's
      # endpoints in its subnets, which a VM reaches by name
      # (TestManagedKafkaFromVMs), and the Connect worker subnets'
      # checks.
      # Round 6: Secret Manager for a Connect cluster's secret_paths (the
      # Generic PostgreSQL Source's password, TestManagedKafkaDebeziumPrivateIP).
      SERVICES=managedkafka,pubsub,storage,kms,privateca,bigquery,cloudsql,compute,secretmanager
      TEST_VARS+=,MANAGEDKAFKA,MANAGEDKAFKA_BROKERS,MANAGEDKAFKA_MTLS,MANAGEDKAFKA_CA,TOFU,PUBSUB,STORAGE,RESOURCEMANAGER,KMS,PRIVATECA,BIGQUERY,BIGQUERY_PROJECT,CLOUDSQL,CLOUDSQL_PASSWORD,SQLADMIN,CLOUDSQL_CONNECTOR,COMPUTE,CLOUDDNS,SECRETS
      COMPAT_RUN=$COMPAT_MANAGED_KAFKA_TESTS
      COMPAT_TIMEOUT=14m ;;
    bqforecast)
      # BigQuery's TimesFM functions (#2293, COMPAT_BQ_FORECAST_TESTS): the
      # switch compat-env.sh has no source for lets the instance start
      # TimesFM and download its checkpoint.
      SERVICES=bigquery
      TEST_VARS+=,BIGQUERY,BIGQUERY_PROJECT
      export CLOUDBURROW_TEST_TIMESFM=1
      # The gated models' fixture (#2295), for `up` and the tests: a fake
      # hub and a stub model; it accepts no licence.
      export CLOUDBURROW_TEST_GATED_MODEL_FIXTURE=1
      COMPAT_RUN=$COMPAT_BQ_FORECAST_TESTS
      COMPAT_TIMEOUT=15m ;;
    mgtimesfm|mgtimesfm1)
      # Model Garden's TimesFM (#2292, COMPAT_MG_TIMESFM_TESTS and
      # COMPAT_MG_TIMESFM1_TESTS): Cloud Run alone starts the local Agent
      # Platform endpoint (LOCALAI) that serves Model Garden, and the
      # switch compat-env.sh has no source for lets the tests deploy
      # TimesFM and download its checkpoints.
      SERVICES=run
      TEST_VARS+=,LOCALAI
      export CLOUDBURROW_TEST_TIMESFM=1
      if [ "$1" = mgtimesfm ]; then COMPAT_RUN=$COMPAT_MG_TIMESFM_TESTS; else COMPAT_RUN=$COMPAT_MG_TIMESFM1_TESTS; fi
      COMPAT_TIMEOUT=13m ;;
    emulators)
      # pubsub for TestEmulatorsBehindAFrontRefuseOtherPods (#1114), which
      # dials both emulators from a pod; PUBSUB is not exported, so the
      # Pub/Sub tests stay in the storage shard.
      SERVICES=spanner,datastore,firestore,bigtable,bigquery,storage,pubsub,logging,kms
      # logging for the sinks that deliver to Cloud Storage, Pub/Sub and
      # BigQuery (#1404), as SINK_LOGGING, SINK_STORAGE and SINK_PUBSUB, so
      # those suites stay in their shards; the copies to a Cloud Storage
      # bucket (#1394) run here under the same names. Cloud Storage again as
      # FIRESTORE_STORAGE, for Firestore's exports and imports (#1500), and
      # as BQML_STORAGE, for BigQuery ML's imported models (#1761).
      # Spanner with its REST API for Terraform (#1331), Datastore (#307),
      # Firestore and Bigtable (#346), and BigQuery with the one
      # project its emulator serves (#277); the pod that dials its Service
      # on an instance without Cloud Run (#902) uses the cluster. Cloud
      # Storage runs for BigQuery's loads from gs:// URIs (#919), whose
      # test finds its endpoint with `cloudburrow env`; STORAGE is not
      # exported, so the Cloud Storage tests stay in the storage shard.
      # Cloud SQL and Backup and DR run in the sql shard (#1472), and
      # Memorystore in the memorystore shard (#1568).
      # Resource Manager as BIGQUERY_RESOURCEMANAGER (#1392): only
      # BigQuery's JOBS_BY_FOLDER test and the purged project's data test
      # (#1568) read it, so the Resource Manager tests stay in storage;
      # so does FIRESTORE_RESOURCEMANAGER, for the Firestore with MongoDB
      # compatibility tests that grant a sign-in's principal its roles
      # (#1738, #1742, #1743), with FIRESTORE_MONGODB_CA, the CA of the
      # endpoint since it serves TLS only (without the two the MongoDB
      # tests ran in no shard, #1761).
      # The Logging tests that need BigQuery (linked datasets, Log Analytics)
      # or Cloud Storage (the copies) read SINK_LOGGING and SINK_STORAGE, and
      # the copies from a folder LOGGING_RESOURCEMANAGER (#1568).
      # Cloud KMS as CMEK_KMS, for Firestore's customer-managed keys
      # (#1881), so the KMS suite stays in served.
      # The BigQuery Data Transfer Service (#1948), served with BigQuery.
      # BigQuery sharing (Analytics Hub, #1960), served with BigQuery.
      # The Firebase Rules API (#2048), served with Firestore.
      TEST_VARS+=,DATATRANSFER,ANALYTICSHUB,FIREBASERULES,LOGGING_RESOURCEMANAGER,SPANNER,SPANNER_REST,DATASTORE,FIRESTORE,FIRESTORE_MONGODB,FIRESTORE_MONGODB_CA,FIRESTORE_RESOURCEMANAGER,BIGTABLE,BIGQUERY,BIGQUERY_STORAGE,BIGQUERY_PROJECT,BIGQUERY_RESOURCEMANAGER,SINK_LOGGING,SINK_STORAGE,SINK_PUBSUB,FIRESTORE_STORAGE,BQML_STORAGE,CMEK_KMS
      # Firestore's probe documents and named database (#1636): written
      # alone, as a front-state reset in the suite forgets the database.
      SETUP_TESTS="TestFirestoreRestartSetup"
      PROBE_TESTS="TestDatastoreAcrossRestart TestFirestoreAcrossRestart"
      PROBE_VARS=CREDENTIALS,DATASTORE,FIRESTORE
      # The probe entity TestDatastoreAcrossRestart reads is the suite's,
      # written by TestDatastoreSurvivesAPodRestart; and the Node.js suite.
      # The Node.js suite's box image (#2174), built on the part's cold
      # Docker: about 40 s, less the host npm install it replaces. 280, not
      # 235, since #2621: the first part's job ran 468 s past its tests'
      # planned seconds (90th percentile), 344 more than the others'.
      PART1_TESTS="TestDatastoreSurvivesAPodRestart" PART1_SECONDS=280 ;;
    memorystore)
      # Memorystore for Redis (#296), Redis Cluster and Valkey, split from
      # the emulators shard (#1568). Cloud Storage for the exports and
      # imports, whose tests find it with `cloudburrow env`; STORAGE is not
      # exported, so the Cloud Storage tests stay in the storage shard.
      # Cloud KMS as CMEK_KMS, for the customer-managed keys, so the KMS
      # suite stays in served.
      # Resource Manager, which every instance serves, as
      # MEMORYSTORE_RESOURCEMANAGER, for the principals the IAM auth tests
      # grant the connect roles to (#1614), so the Resource Manager suite
      # stays in storage.
      # Certificate Authority Service as MEMORYSTORE_PRIVATECA, for a Redis
      # cluster's customer-managed CA (#1907), so the privateca suite stays
      # in its own shard.
      # Compute Engine (#1936) as MEMORYSTORE_COMPUTE: networks and
      # reserved ranges are checked against its networks.
      SERVICES=memorystore,storage,kms,privateca,compute
      TEST_VARS+=,MEMORYSTORE,MEMORYSTORE_ADMIN,MEMORYSTORE_PROJECT,CMEK_KMS,MEMORYSTORE_RESOURCEMANAGER,MEMORYSTORE_PRIVATECA,MEMORYSTORE_COMPUTE
      # A created Memorystore instance follows the mode too (#1302), with RDB
      # persistence as well (#1384), and Redis clusters and Valkey instances
      # with and without persistence_config (#1557).
      PROBE_TESTS="TestMemorystoreAcrossRestart TestMemorystoreCreatedAcrossRestart TestMemorystoreRDBAcrossRestart TestMemorystoreClustersAcrossRestart"
      PROBE_VARS=CREDENTIALS,MEMORYSTORE,MEMORYSTORE_ADMIN,MEMORYSTORE_PROJECT
      # TestMemorystoreAcrossRestart's key is TestMemorystoreDataPlane's.
      PART1_TESTS="TestMemorystoreDataPlane" PART1_SECONDS=125 ;;
    sql|sqlreplicas|alloydb|alloydbmetrics)
      # Cloud SQL for PostgreSQL (#311, #584) and for MySQL with its
      # generated password (#297), the Cloud SQL Admin API over both
      # servers (#1301), and the Backup and DR Service over their backups
      # (#1433), split from the emulators shard (#1472). Cloud Storage for
      # the imports, exports and Auth Proxy test's buckets, which the tests
      # find with `cloudburrow env`; STORAGE is not exported, so the Cloud
      # Storage tests stay in the storage shard. The connector listens at
      # its default 3307 (no --cloudsql-connector), the one port Google's
      # Auth Proxy dials, so TestCloudSQLAuthProxyBinary runs here with the
      # binary ci.yml installs from `make cloud-sql-proxy` (#1421).
      # CLOUDSQL_CONNECTOR is still exported (empty, so unset, in CI): a
      # local run whose instance has --cloudsql-connector elsewhere, beside
      # the demo's 3307, must redirect there; without it the tests dialled
      # the demo's listener (#3031).
      # Secret Manager for the console's Run SQL (Data API), whose password
      # is a secret version (TestCloudSQLInstanceActionsThroughThePage);
      # SECRETS is not in TEST_VARS, so the Secret Manager tests stay in
      # the storage and run shards.
      # Cloud KMS as CMEK_KMS, for a backup vault's customer-managed key;
      # Secret Manager as CLOUDSQL_SECRETS, for the Data API's password; and
      # Cloud Storage as NOPUBSUB_STORAGE, on an instance that serves no
      # Pub/Sub, for the notifications' refusal (#1568). Resource Manager,
      # which every instance serves, as SQL_RESOURCEMANAGER, for the purged
      # project's Cloud SQL and Backup and DR and for Backup and DR's
      # folder fetch (#1568); CMEK_KMS for Cloud SQL's customer-managed
      # keys too. Certificate Authority Service as SQL_PRIVATECA, for
      # CUSTOMER_MANAGED_CAS_CA's CA pools (#1834), so the privateca suite
      # stays in its own shard. Service Usage, always served, as
      # SQL_SERVICEUSAGE, for gcloud privateca roots create's
      # generateServiceIdentity of the CA service agent (#1834).
      # Cloud Logging as SQL_LOGGING, for Backup and DR's job logs (#1924);
      # LOGGING is not in TEST_VARS, so the Logging suites stay in theirs.
      # Compute Engine (#1936) as SQL_COMPUTE: private networks are
      # checked against its networks.
      # AlloyDB for PostgreSQL (#2191), whose
      # servers are PostgreSQL deployments as Cloud SQL's are, and its
      # connectors' listener when it is not at port 5433.
      # Cloud Monitoring as SQL_MONITORING (#2163), for managed connection
      # pooling's metrics; MONITORING is not exported, so the Monitoring
      # suites stay in theirs.
      # Database Migration Service (#2252), whose destinations are this
      # shard's Cloud SQL instances and AlloyDB clusters. Datastream
      # (#3040), whose sources are this shard's Cloud SQL instances: its
      # tests run in alloydb, with BigQuery.
      SERVICES=cloudsql,cloudsql-mysql,backupdr,storage,secretmanager,kms,privateca,logging,compute,monitoring,alloydb,datamigration,datastream
      # AlloyDB's customer-managed keys checked every 10 s, not Google's
      # five minutes, and its encrypted volumes started at 512 MiB, not
      # 10 GiB, so TestAlloyDBCMEK sees a cluster stop and start and
      # TestAlloyDBCMEKVolumeGrows sees a volume grow (#2313).
      UP_FLAGS=(--alloydb-key-check-interval 10s --alloydb-volume-initial-mib 512)
      TEST_VARS+=,MYSQL,MYSQL_PASSWORD,CLOUDSQL,CLOUDSQL_PASSWORD,SQLADMIN,CLOUDSQL_CONNECTOR,BACKUPDR,CMEK_KMS,CLOUDSQL_SECRETS,NOPUBSUB_STORAGE,SQL_RESOURCEMANAGER,SQL_SERVICEUSAGE,SQL_PRIVATECA,SQL_LOGGING,SQL_COMPUTE,SQL_MONITORING,ALLOYDB,ALLOYDB_CONNECTOR,ALLOYDB_TLS,ALLOYDB_CA,DATAMIGRATION
      # The replica tests run in sqlreplicas and the AlloyDB and Database
      # Migration Service tests in alloydb, against the same instance, and
      # the restart probes in sql.
      if [ "$1" = sqlreplicas ]; then
        COMPAT_RUN=$COMPAT_SQL_REPLICA_TESTS
      elif [ "$1" = alloydb ]; then
        COMPAT_RUN=$COMPAT_SQL_ALLOYDB_TESTS
        COMPAT_SKIP="$COMPAT_SQL_ALLOYDB_METRICS_TESTS|$COMPAT_ALLOYDB_AI_TESTS"
        # BigQuery as ALLOYDB_BIGQUERY (#2317), for bigquery_fdw's foreign
        # tables over the instance's BigQuery; BIGQUERY is not exported, so
        # the BigQuery suites stay in theirs. BIGQUERY_PROJECT, the one
        # project BigQuery serves.
        SERVICES+=,bigquery
        TEST_VARS+=,ALLOYDB_BIGQUERY,BIGQUERY_PROJECT
        # Datastream (#3040): its streams write NOPUBSUB_STORAGE's Cloud
        # Storage and ALLOYDB_BIGQUERY's BigQuery.
        TEST_VARS+=,DATASTREAM
      elif [ "$1" = alloydbmetrics ]; then
        COMPAT_RUN=$COMPAT_SQL_ALLOYDB_METRICS_TESTS
      else
        # MySQL's ML tests run in alloydbai, with the local endpoint (#2454).
        COMPAT_SKIP="$COMPAT_SQL_REPLICA_TESTS|$COMPAT_SQL_ALLOYDB_TESTS|$COMPAT_ALLOYDB_AI_TESTS"
        # Cloud SQL for PostgreSQL (#701): a table with a row.
        SETUP_TESTS="TestCloudSQLRestartSetup"
        PROBE_TESTS="TestCloudSQLMySQLAcrossRestart TestCloudSQLAcrossRestart"
        PROBE_VARS=CREDENTIALS,MYSQL,MYSQL_PASSWORD,CLOUDSQL,CLOUDSQL_PASSWORD
        # TestCloudSQLMySQLAcrossRestart's row is TestCloudSQLMySQLDataPlane's.
        # 160, not 120, since #2621: the first part ran 325 s past its
        # tests' planned seconds (90th percentile; 13.4 minutes in main
        # run 47703074587), 129 more than the others.
        PART1_TESTS="TestCloudSQLMySQLDataPlane" PART1_SECONDS=160
      fi ;;
    *) echo "unknown shard $1" >&2; return 1 ;;
  esac
  # The pinned gcloud, in the shards whose services its tests use (#694);
  # bq's (#696) run in the emulators shard, with BigQuery, and in
  # bqforecast (#2293), and gcloud sql's in the sql shard.
  case "$1" in
    storage|served|gke|gkeupgrade|computevms|vpcvms|run|crossservice|scale|emulators|memorystore|sql|sqlreplicas|alloydb|alloydbmetrics|alloydbai|bqforecast|managedkafka) TEST_VARS+=,GCLOUD ;;
  esac
}

# compat_browser_prepare <shard>: readies the instance the browser step
# brought up again for its tests. In the localai shard (#1985), loads
# EmbeddingGemma 2, which the compat suite downloaded into the state
# directory and loaded, and which a restart leaves unloaded: the Embeddings
# page's image, audio and PDF tests skip without it. Reads
# CLOUDBURROW_TEST_CONTROL and CLOUDBURROW_TEST_ADMIN_TOKEN, and prints
# neither.
compat_browser_prepare() {
  case "$1" in
    # BigQuery Studio's notebook runtime tests (#2094) build the runtime
    # image on the first Connect, so they run only with this switch.
    spark) export CLOUDBURROW_TEST_NOTEBOOK_RUNTIME=1 ;;
    localai)
      local control=${CLOUDBURROW_TEST_CONTROL:?} code
      case "$control" in http://*) ;; *) control="http://$control" ;; esac
      code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H @- \
        "$control/admin/local-models/embeddinggemma-2-onnx-community/load" <<EOF2
Authorization: Bearer ${CLOUDBURROW_TEST_ADMIN_TOKEN:?}
EOF2
      )
      [ "$code" = 200 ] || { echo "loading embeddinggemma-2-onnx-community answered $code" >&2; return 1; } ;;
  esac
}

# compat_remote_exports <shard> <env.json>: what the remotehosts shard's
# compat tests read beside compat-env.sh's variables: the DOCKER_HOST
# `cloudburrow env` names for the instance, so docker and kind reach the
# host, and the instance's ingress, which the host publishes and the
# instance forwards here (test/compat/README.md).
compat_remote_exports() {
  [ "$1" = remotehosts ] || return 0
  local docker ingress
  docker=$(jq -r '.DOCKER_HOST // empty' "$2")
  ingress=$(jq -r '.CLOUDBURROW_INGRESS // empty | sub("^.*:"; "")' "$2")
  [ -n "$docker" ] && [ -n "$ingress" ] || { echo "the remotehosts instance's env names no DOCKER_HOST or ingress: is it on its host?" >&2; return 1; }
  export DOCKER_HOST="$docker" CLOUDBURROW_TEST_REMOTE_INGRESS="127.0.0.1:$ingress"
}

# compat_setup_exports <shard> <dir>: exports what the shard's restart
# probe setup tests read, their fixture files in <dir>. They stay exported
# for the probes after the restart.
compat_setup_exports() {
  case "$1" in
    served)  export CLOUDBURROW_TEST_KMS_PROBE="$2/kms-probe.json" ;;
    # The gke shard runs TestGKELogsRestartSetup since #2221 split it off
    # served's tests (main run 45422957668, attempt 2: it skipped there).
    gke)     export CLOUDBURROW_TEST_GKE_LOGS_PROBE="$2/gke-logs-probe.json" ;;
    storage) export CLOUDBURROW_TEST_SECRETS_PROBE="$2/secrets-probe.json" \
               CLOUDBURROW_TEST_TASKS_PROBE="$2/tasks-probe.json" \
               CLOUDBURROW_TEST_SCHEDULER_PROBE="$2/scheduler-probe.json" \
               CLOUDBURROW_TEST_STORAGE_RESTART_PROBE="setup:$2/storage-restart-probe.json" ;;
    run) export CLOUDBURROW_TEST_WORKFLOWS_PROBE="$2/workflows-probe.json" \
           CLOUDBURROW_TEST_METADATA_BOOT_PROBE="$2/metadata-boot-probe.json" ;;
    sql) export CLOUDBURROW_TEST_CLOUDSQL_SETUP=1 ;;
    computevms) export CLOUDBURROW_TEST_COMPUTE_REOPEN_PROBE="$2/compute-reopen-probe.json" \
                  CLOUDBURROW_TEST_COMPUTE_TUNNELS_PROBE="$2/compute-tunnels-probe.json" ;;
    emulators) export CLOUDBURROW_TEST_FIRESTORE_SETUP=1 ;;
  esac
}

# compat_probe_expect <present|absent> <dir>: NAME=value lines, what each
# restart probe expects to find after the restart, and the storage probe's
# fixture in <dir>.
compat_probe_expect() {
  local v
  for v in MEMORYSTORE MYSQL CLOUDSQL DATASTORE FIRESTORE KMS SECRETS TASKS SCHEDULER WORKFLOWS GKE_LOGS COMPUTE_REOPEN COMPUTE_TUNNELS METADATA_BOOT; do
    echo "CLOUDBURROW_TEST_${v}_EXPECT=$1"
  done
  echo "CLOUDBURROW_TEST_STORAGE_RESTART_PROBE=$1:$2/storage-restart-probe.json"
}

# compat_parts <shard>: how many parts ci.yml, or nightly-sql-ephemeral.yml
# for a nightly shard, splits the shard into (COMPAT_SHARD_PARTS,
# COMPAT_NIGHTLY_SHARD_PARTS).
compat_parts() {
  local e
  for e in $COMPAT_SHARD_PARTS $COMPAT_NIGHTLY_SHARD_PARTS; do
    if [ "${e%%:*}" = "$1" ]; then echo "${e#*:}"; return 0; fi
  done
  echo "compat_parts: no parts for shard $1" >&2
  return 1
}

# compat_matrix [<shard>...]: ci.yml's compat matrix, every part of every
# shard in COMPAT_SHARDS's order, as
# {"include":[{"shard":..,"part":..,"parts":..}]}; given shards, theirs
# (nightly-sql-ephemeral.yml's jobs).
compat_matrix() {
  local s n p out="" shards=${*:-$COMPAT_SHARDS}
  for s in $shards; do
    n=$(compat_parts "$s") || return 1
    p=1
    while [ "$p" -le "$n" ]; do
      out="${out:+$out,}{\"shard\":\"$s\",\"part\":$p,\"parts\":$n}"
      p=$((p + 1))
    done
  done
  printf '{"include":[%s]}\n' "$out"
}

# _compat_filter <run> <skip>: the lines of stdin a go test -run <run> and
# -skip <skip> would select by name (all when <run> is empty, none skipped
# when <skip> is), as grep -E reads the patterns, which are plain ERE.
_compat_filter() {
  if [ -n "$2" ]; then
    { grep -E -- "${1:-.}" | grep -vE -- "$2"; } || true
  else
    grep -E -- "${1:-.}" || true
  fi
}

# compat_part_candidates <shard> <compat-list> <browser-list>: every item a
# part of the shard can be given, "kind<TAB>name" a line: its compat tests
# (c), from <compat-list> (the compat test binary's -test.list output) by
# COMPAT_RUN and COMPAT_SKIP, but STEP_TESTS; its browser tests (b), from <browser-list> by
# compat_browser_select's patterns, but those that start an instance of
# their own (w, BROWSER_OWN_INSTANCE, which the browser step runs whatever
# BROWSER_SKIP says); and SHARD_STEPS (x). Calls compat_shard and
# compat_browser_select, whose variables it leaves set.
compat_part_candidates() {
  local shard=$1 x
  compat_shard "$shard" || return 1
  if [ "$shard" != acceptance ]; then
    grep '^Test' "$2" | _compat_filter "$COMPAT_RUN" "$COMPAT_SKIP" |
      awk -v steps=" $STEP_TESTS " '!index(steps, " " $0 " ")' | sed 's/^/c	/'
  fi
  if compat_browser_select "$shard"; then
    grep '^Test' "$3" | _compat_filter "$BROWSER_RUN" "$BROWSER_SKIP${BROWSER_OWN_INSTANCE:+|$BROWSER_OWN_INSTANCE}" | sed 's/^/b	/'
    if [ -n "$BROWSER_OWN_INSTANCE" ]; then
      grep '^Test' "$3" | _compat_filter "$BROWSER_OWN_INSTANCE" "" | sed 's/^/w	/'
    fi
  else
    BROWSER_RUN="" BROWSER_SKIP="" BROWSER_OWN_INSTANCE=""
  fi
  for x in $SHARD_STEPS; do printf 'x\t%s\n' "$x"; done
}

# compat_part_items <shard> <part> <parts> <compat-list> <browser-list>:
# the items of compat_part_candidates that part <part> of <parts> runs,
# "kind<TAB>name" a line. Every candidate is in exactly one part: the
# restart probes, their setup tests and PART1_TESTS in the first; the rest
# by their time in COMPAT_DURATIONS, longest first, each to the part with
# the least so far (the first starting at PART1_SECONDS); and those with no
# time there (new tests, and the ones that skip or take under 2 s) by a
# hash of their name. An own-instance browser test (w) or a shard step (x)
# gets a part of its own past the first, which no other item joins, so
# that part starts no instance of the shard (run 46208758112: a walk-through
# phase beside one compat test lost the instance's start to it). Deterministic: ci.yml's parts and compat-coverage
# compute the same split from the same binaries and file.
compat_part_items() {
  local shard=$1 part=$2 parts=$3 cands
  [ -r "$COMPAT_DURATIONS" ] || { echo "compat_part_items: no $COMPAT_DURATIONS" >&2; return 1; }
  # The candidates come from a subshell: the shard's variables are set
  # here too, for the pins below and for the caller.
  compat_shard "$shard" || return 1
  compat_browser_select "$shard" || BROWSER_RUN="" BROWSER_SKIP="" BROWSER_OWN_INSTANCE=""
  cands=$(compat_part_candidates "$shard" "$4" "$5") || return 1
  [ -n "$cands" ] || return 0
  printf '%s\n' "$cands" |
    LC_ALL=C awk -F '\t' -v shard="$shard" -v pins=" $SETUP_TESTS $PROBE_TESTS $PART1_TESTS " -v durfile="$COMPAT_DURATIONS" '
      BEGIN {
        while ((getline line < durfile) > 0) {
          if (line ~ /^#/ || line == "") continue
          split(line, f, "\t")
          if (f[1] == shard) w[f[2] "\t" f[3]] = f[4] + 0
        }
      }
      NF == 2 {
        k = $1 "\t" $2
        print (index(pins, " " $2 " ") ? "0" : ($1 == "w" || $1 == "x") ? "1" : "2") "\t" ((k in w) ? w[k] : -1) "\t" k
      }' |
    LC_ALL=C sort -t "	" -k1,1 -k2,2nr -k3,3 -k4,4 |
    LC_ALL=C awk -F '\t' -v parts="$parts" -v part="$part" -v preload="${PART1_SECONDS:-0}" '
      BEGIN {
        for (i = 1; i <= parts; i++) load[i] = 0
        load[1] = preload
        for (i = 32; i < 127; i++) ord[sprintf("%c", i)] = i
      }
      {
        if ($1 == "0") {
          b = 1
        } else if ($3 == "w" || $3 == "x") {
          # An own-instance browser test or a shard step: a part of its
          # own past the first, so it starts no instance of the shard.
          b = 0
          for (i = 2; i <= parts; i++) if (!own[i] && (b == 0 || load[i] < load[b])) b = i
          if (b == 0) for (i = 1; i <= parts; i++) if (b == 0 || load[i] < load[b]) b = i
          own[b] = 1
        } else if ($2 >= 0) {
          b = 0
          for (i = 1; i <= parts; i++) if (!own[i] && (b == 0 || load[i] < load[b])) b = i
          if (b == 0) b = 1
        } else {
          h = 5381
          for (i = 1; i <= length($4); i++) h = (h * 33 + ord[substr($4, i, 1)]) % 2147483647
          n = 0
          for (i = 1; i <= parts; i++) if (!own[i]) free[++n] = i
          b = n ? free[h % n + 1] : h % parts + 1
        }
        if ($2 > 0) load[b] += $2
        if (b == part) print $3 "\t" $4
      }'
}

# compat_part_seconds <shard> <items>: the seconds compat-durations.tsv
# plans for a part's items (compat_part_items' output, "<kind>\t<name>"
# lines), a test it has no row for counted as nothing, and each walk-through
# phase's own setup and checks (w, COMPAT_WALK_PHASE_SECONDS) besides its
# test's row (#3048). ci.yml's "Check the time setup left" holds the part's
# remaining time to it.
compat_part_seconds() {
  local shard=$1 items=$2
  [ -r "$COMPAT_DURATIONS" ] || { echo "compat_part_seconds: no $COMPAT_DURATIONS" >&2; return 1; }
  LC_ALL=C awk -F '\t' -v shard="$shard" -v durfile="$COMPAT_DURATIONS" -v phase="$COMPAT_WALK_PHASE_SECONDS" '
    BEGIN {
      while ((getline line < durfile) > 0) {
        if (line ~ /^#/ || line == "") continue
        split(line, f, "\t")
        if (f[1] == shard) w[f[2] "\t" f[3]] = f[4] + 0
      }
    }
    NF >= 2 { s += w[$1 "\t" $2] + ($1 == "w" ? phase : 0) }
    END { printf "%d\n", s + 0.5 }' "$items"
}

# compat_test_seconds <shard> <kind> <name>: one test's row in
# compat-durations.tsv (0 without one), alone: ci.yml gives a walk-through
# phase its test's as WALK_TEST_SECONDS, by when remote-compute-shard.sh
# must start the test (walk_start_by, #3048).
compat_test_seconds() {
  [ -r "$COMPAT_DURATIONS" ] || { echo "compat_test_seconds: no $COMPAT_DURATIONS" >&2; return 1; }
  LC_ALL=C awk -F '\t' -v k="$1\t$2\t$3" '
    !/^#/ && NF == 4 && ($1 "\t" $2 "\t" $3) == k { s = $4 + 0 }
    END { printf "%d\n", s + 0.5 }' "$COMPAT_DURATIONS"
}

# compat_part_tests <items>: the part's test lines among its items
# (compat_part_items' output): its compat tests (c), its browser tests on
# the shard's instance (b) and on an instance of their own (w), none of its
# shard's steps (x). ci.yml's second "setup ran long" gate, once the
# instance is up, holds what is left of the part's time to their
# compat_part_seconds: all of them are still to run, the browser tests
# after the compat tests. Counting the compat tests alone let main run
# 49268166348's run 21/29 (Landing 220) start them with 309 s left for 297
# s planned, and its browser test, planned at 53 s, then had 38 s and
# timed out in its last subtest.
compat_part_tests() {
  LC_ALL=C awk -F '\t' '$1 == "c" || $1 == "b" || $1 == "w"' "$1"
}

# compat_part_budget <shard>: the most seconds of tests a part of the shard
# may plan (COMPAT_SHARD_PART_SECONDS, else COMPAT_PART_SECONDS).
compat_part_budget() {
  local e
  for e in $COMPAT_SHARD_PART_SECONDS; do
    if [ "${e%%:*}" = "$1" ]; then echo "${e#*:}"; return 0; fi
  done
  echo "$COMPAT_PART_SECONDS"
}

# compat_part_vm <shard> <items>: true when a part of shard with those
# items (compat_part_items' list) loads Compute Engine's VM images: in a
# shard of COMPAT_VM_SIDE_SHARDS when one of its tests matches
# COMPAT_VM_IMAGE_TESTS, in any other shard always (the part step adds
# that its instance serves Compute Engine).
compat_part_vm() {
  case " $COMPAT_VM_SIDE_SHARDS " in
  *" $1 "*)
    if cut -f2 "$2" | grep -Eq "$COMPAT_VM_IMAGE_TESTS"; then echo true; else echo false; fi ;;
  *) echo true ;;
  esac
}

# compat_part_test_images <items>: the test images (COMPAT_TEST_IMAGES) a
# part with those items (compat_part_items' list) loads, space-separated, in
# COMPAT_TEST_IMAGES' order: each whose COMPAT_TEST_IMAGE_TESTS_<name>
# matches one of its tests. Empty when it runs none.
compat_part_test_images() {
  local n v out=""
  for n in $COMPAT_TEST_IMAGES; do
    v=COMPAT_TEST_IMAGE_TESTS_$n
    if cut -f2 "$1" | grep -Eq "${!v}"; then out="$out${out:+ }$n"; fi
  done
  echo "$out"
}

# compat_part_maven_fixtures <items>: the fixtures (COMPAT_MAVEN_FIXTURES)
# whose Maven downloads a part with those items fetches, space-separated, in
# COMPAT_MAVEN_FIXTURES' order: each whose COMPAT_MAVEN_FIXTURE_TESTS_<name>
# matches one of its tests. Empty when it runs none.
compat_part_maven_fixtures() {
  local n v out=""
  for n in $COMPAT_MAVEN_FIXTURES; do
    v=COMPAT_MAVEN_FIXTURE_TESTS_$n
    if cut -f2 "$1" | grep -Eq "${!v}"; then out="$out${out:+ }$n"; fi
  done
  echo "$out"
}

# compat_part_apache_downloads <items>: "true" when a part with those items
# runs a test of COMPAT_APACHE_DOWNLOAD_TESTS, which needs the Apache
# downloads (.github/actions/apache-downloads), else "false".
compat_part_apache_downloads() {
  if cut -f2 "$1" | grep -Eq "$COMPAT_APACHE_DOWNLOAD_TESTS"; then echo true; else echo false; fi
}

# compat_part_alloydb_majors <items>: the PostgreSQL major versions of the
# AlloyDB servers a part's items (compat_part_items' output, "<kind>\t<name>"
# lines) start, by test/alloydb-versions.tsv's third column (ALLOYDB_VERSIONS): ascending,
# space-separated, each once, and nothing when none does. ci.yml's and
# nightly-sql-ephemeral.yml's parts load those versions' alloydb-images
# artifacts and no others (.github/actions/load-alloydb-images, #2621).
# Fails on a row whose versions are not 14 to 18.
compat_part_alloydb_majors() {
  local items=$1
  [ -r "$ALLOYDB_VERSIONS" ] || { echo "compat_part_alloydb_majors: no $ALLOYDB_VERSIONS" >&2; return 1; }
  LC_ALL=C awk -F '\t' -v vfile="$ALLOYDB_VERSIONS" '
    BEGIN {
      while ((getline line < vfile) > 0) {
        if (line ~ /^#/ || line == "") continue
        split(line, f, "\t")
        if (f[3] == "-") continue
        n = split(f[3], m, ",")
        for (i = 1; i <= n; i++) {
          if (m[i] !~ /^1[4-8]$/) { printf "compat_part_alloydb_majors: %s: %s: version %s is not 14 to 18\n", vfile, f[2], m[i] > "/dev/stderr"; bad = 1; exit 1 }
          v[f[1] "\t" f[2]] = v[f[1] "\t" f[2]] " " m[i]
        }
      }
    }
    NF >= 2 && (($1 "\t" $2) in v) {
      n = split(v[$1 "\t" $2], m, " ")
      for (i = 1; i <= n; i++) want[m[i]] = 1
    }
    END {
      if (bad) exit 1
      out = ""
      for (x = 14; x <= 18; x++) if (want[x]) out = out (out == "" ? "" : " ") x
      print out
    }' "$items"
}

# The official Spanner clients export built-in metrics to Google's Cloud
# Monitoring whatever endpoint they dial unless this is "true" (ci.yml sets
# it for every job too; scripts/compat-env.sh prints it).
export SPANNER_DISABLE_BUILTIN_METRICS=true

# compat_part_cloudsql_majors <items> [services]: the versions whose Cloud
# SQL ML image a part whose instance serves Cloud SQL loads, which the
# cloudsql-ml-images job builds once a run. PostgreSQL's majors (12 to 18;
# #2556: every PostgreSQL 12+ server runs its version's google_ml_integration
# image): 17, the version the suites' helpers start, and every
# POSTGRES_<major> the part's compat and browser tests' own functions name
# (compat_part_items' "<kind>\t<name>" lines). Then, when services (the
# shard's SERVICES, comma-separated) has cloudsql-mysql, MySQL's (#2732:
# every MySQL 8.0.36+ server runs its version's Agent Platform integration
# image): mysql-8.4, the version the suites' MySQL helpers start, and
# mysql-8.0 when those functions name MYSQL_8_0 or MYSQL_8_0_36 and later,
# and mysql-9.7 when they name MYSQL_9_7 (#3027).
# Ascending, space-separated. The part's instance builds no other
# (CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES, #3342): a server of a version a
# test reaches through a helper alone fails its start naming the variable,
# so a helper that starts another version must be named here. A raw
# string's own column-0 "}" (a Terraform module's) does not end the
# function: until #3342 it did, and TestTerraformSQLDatabaseVersion's
# POSTGRES_14 and POSTGRES_15 were missed.
compat_part_cloudsql_majors() {
  local items=$1 services=${2-} root mysql=0
  case ",$services," in *,cloudsql-mysql,*) mysql=1 ;; esac
  root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
  LC_ALL=C awk -F '\t' -v mysql="$mysql" '
    FNR == NR { if (($1 == "c" || $1 == "b") && NF >= 2) want["func " $2 "("] = 1; next }
    FNR == 1 { raw = 0 }
    # A line with an odd number of backquotes opens or closes a raw string.
    { n = gsub(/`/, "`"); if (n % 2) raw = !raw; if (raw || n % 2) { if (in_) body(); next } }
    /^func Test/ { name = $0; sub(/\(.*/, "(", name); in_ = (name in want); next }
    /^}/ { in_ = 0 }
    in_ { body() }
    function body(  s, v) {
      s = $0
      while (match(s, /POSTGRES_1[2-8]/)) { m[substr(s, RSTART + 9, 2)] = 1; s = substr(s, RSTART + RLENGTH) }
      s = $0
      while (match(s, /MYSQL_8_0(_[0-9]+)?/)) {
        v = substr(s, RSTART, RLENGTH)
        if (v == "MYSQL_8_0" || substr(v, 11) + 0 >= 36) my80 = 1
        s = substr(s, RSTART + RLENGTH)
      }
      if ($0 ~ /MYSQL_9_7/) my97 = 1
    }
    END {
      m["17"] = 1
      out = ""
      for (x = 12; x <= 18; x++) if (m[x ""]) out = out (out == "" ? "" : " ") x
      if (mysql) {
        if (my80) out = out " mysql-8.0"
        out = out " mysql-8.4"
        if (my97) out = out " mysql-9.7"
      }
      print out
    }' "$items" "$root"/test/compat/*_test.go "$root"/test/browser/*_test.go
}
