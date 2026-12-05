/*
@superschematic/http-runtime/providers: the runtime extension points
(D159). Six interfaces a running app calls, each implemented by a provider
package: a credential provider, a channel adapter, a sandbox provider, a
model provider, a file processor and a search provider. A package exports a
definition (defineProvider) and declares the same in its package.json; a
server reads the providers its environment configures with providersFrom.
*/

export { SECRET_MASK, SecretValue, type Revealable } from '../secret.js';
export { CALLER_KEY, contractOf, extensionSubject, providerConfigField, RUNTIME_CONTRACTS, type RuntimeContract, type RuntimeInterface } from './contracts.js';
export {
  applyInjection,
  Injection,
  InjectionError,
  useCredential,
  type CredentialKind,
  type CredentialListing,
  type CredentialProvider,
  type CredentialQuery,
  type CredentialUse,
  type CredentialWriteInput,
  type CredentialWriteResult,
  type InjectionRunner,
  type InjectionTarget,
  type UseCredential,
} from './credentials.js';
export type {
  ChannelAdapter,
  ChannelDeliveryMode,
  ChannelHealth,
  DeliveryState,
  DeliveryStatus,
  InboundAttachment,
  InboundAuthentication,
  InboundMessage,
  InboundMessageMetadata,
  OutboundMessage,
  OutboundWake,
  PushPlatform,
  SendResult,
  WakePriority,
  WakeSendResult,
  WebhookRequest,
} from './channel.js';
export {
  CAPABILITY_PROFILES,
  defaultInternetForProfile,
  isDigestPinnedImage,
  REMOTE_AGENT_PROTOCOL_VERSION,
  RemoteAgentLaunchError,
  SANDBOX_SIZE_LIMITS,
  SANDBOX_SIZES,
  validateRemoteAgentLaunchSpec,
  type CapabilityProfile,
  type RemoteAgentLauncher,
  type RemoteAgentLaunchResult,
  type RemoteAgentLaunchSpec,
  type SandboxCost,
  type SandboxInstance,
  type SandboxProvider,
  type SandboxSize,
  type SandboxSpec,
  type SandboxState,
  type SandboxStatus,
} from './sandbox.js';
export {
  runAgentInstance,
  type AgentInstanceOptions,
  type AgentInstanceResult,
  type BrokeredFetchRequest,
  type BrokeredFetchResponse,
  type SandboxToolContext,
  type SandboxToolHandler,
} from './agent-runner.js';
export {
  estimateMessageBytes,
  estimateModelContentBytes,
  isContextOverflowError,
  isUnsupportedImageError,
  modelContentText,
  ModelProviderError,
  stripBinaryContentBlocks,
  stripUnsupportedImages,
  UNSUPPORTED_IMAGE_PLACEHOLDER,
  VISUAL_DOCUMENT_PRESSURE_BYTES,
  VISUAL_IMAGE_PRESSURE_BYTES,
  type ModelCompletion,
  type ModelContentBlock,
  type ModelEmbedding,
  type ModelEmbedRequest,
  type ModelMessage,
  type ModelProvider,
  type ModelProviderErrorKind,
  type ModelStreamEvent,
  type ModelTool,
  type ModelToolCall,
  type ModelTurn,
  type ModelUsage,
} from './model.js';
export {
  readsMediaType,
  type ExtractedText,
  type FileInput,
  type FileProcessor,
  type InspectOptions,
  type MediaMetadata,
  type Preview,
  type PreviewFormat,
  type PreviewOptions,
  type SanitizeOptions,
  type SanitizeResult,
} from './files.js';
export type { PlaceResult, PlacesQuery, SearchProvider, SearchQuery, SearchResult } from './search.js';
export {
  checkProviderInstance,
  checkProviderPackage,
  defineProvider,
  extensionAuthenticator,
  extensionPrincipal,
  ProviderContractError,
  ProviderSettingError,
  ProviderSettings,
  type ExtensionKey,
  type ProviderContext,
  type ProviderDefinition,
  type ProviderInterfaces,
  type ProviderSettingSpec,
} from './define.js';
export {
  extensionKeysOf,
  ProviderConfigError,
  ProviderNotConfiguredError,
  providersFrom,
  type ConfiguredProvider,
  type Providers,
  type ProvidersOptions,
} from './registry.js';
