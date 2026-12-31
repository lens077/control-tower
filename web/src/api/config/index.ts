import { createClient } from "@connectrpc/connect";
import { ConfigService, ConfigFormat } from "@/gen/api";
import { createAppTransport } from "@/api/transport";

const transport = createAppTransport();

const client = createClient(ConfigService, transport);

export type PresenceMode = "local" | "redis_ttl" | "redis_ttl_degraded";

function presenceMode(value: string | null): PresenceMode {
  switch (value) {
    case "redis_ttl":
    case "redis_ttl_degraded":
      return value;
    default:
      return "local";
  }
}

export interface PutKeyInput {
  namespace: string;
  environment: string;
  key: string;
  format: ConfigFormat;
  value: string;
  comment?: string;
  isSecret?: boolean;
  description?: string;
}

export interface RecycleTarget { deletionId: string; namespace: string; environment: string; key: string }

export interface MachineTokenFilter {
  serviceName?: string;
  environment?: string;
}

export interface IssueMachineTokenInput {
  serviceName: string;
  environment: string;
  allowedNamespaces: string[];
  note: string;
  role?: number;
}

export const configApi = {
  // Use the raw transport for this one endpoint because the server advertises
  // its observation scope in a CORS-exposed response header, not in config data.
  listClientConnections: async (signal?: AbortSignal) => {
    const response = await transport.unary(
      ConfigService.method.listClientConnections,
      signal,
      undefined,
      undefined,
      {},
    );
    return {
      connections: response.message.connections,
      presenceMode: presenceMode(response.header.get("x-config-center-presence-mode")),
    };
  },

  listMachineTokens: (filter: MachineTokenFilter = {}, signal?: AbortSignal) =>
    client.listMachineTokens(
      {
        serviceName: filter.serviceName?.trim() ?? "",
        environment: filter.environment?.trim() ?? "",
      },
      { signal },
    ),

  issueMachineToken: (input: IssueMachineTokenInput, signal?: AbortSignal) =>
    client.issueMachineToken(input, { signal }),

  revokeMachineToken: (id: string, signal?: AbortSignal) =>
    client.revokeMachineToken({ id }, { signal }),

  listNamespaces: (signal?: AbortSignal) => client.listNamespaces({}, { signal }),

  listKeys: (namespace: string, environment: string, keyPrefix = "", signal?: AbortSignal) =>
    client.listKeys({ namespace, environment, keyPrefix }, { signal }),

  getKey: (namespace: string, environment: string, key: string, signal?: AbortSignal) =>
    client.getKey({ namespace, environment, key }, { signal }),

  putKey: (input: PutKeyInput, signal?: AbortSignal) =>
    client.putKey(
      {
        namespace: input.namespace,
        environment: input.environment,
        key: input.key,
        format: input.format,
        value: input.value,
        comment: input.comment ?? "",
        isSecret: input.isSecret ?? false,
        description: input.description ?? "",
      },
      { signal },
    ),

  deleteKey: (namespace: string, environment: string, key: string, expectedEntryId = 0n, expectedVersion = 0, signal?: AbortSignal) =>
    client.deleteKey({ namespace, environment, key, expectedEntryId, expectedVersion }, { signal }),

  // Distinct RPC route; do not fall back to legacy DeleteKey even when the
  // capability query succeeds and a subsequent request reaches an old replica.
  recycleKey: (namespace: string, environment: string, key: string, expectedEntryId: bigint, expectedVersion: number, signal?: AbortSignal) =>
    client.recycleKey({ namespace, environment, key, expectedEntryId, expectedVersion }, { signal }),

  listDeletedKeys: (signal?: AbortSignal) => client.listDeletedKeys({}, { signal }),
  restoreDeletedKey: (target: RecycleTarget, signal?: AbortSignal) =>
    client.restoreDeletedKey(target, { signal }),
  purgeDeletedKey: (target: RecycleTarget, signal?: AbortSignal) =>
    client.purgeDeletedKey(target, { signal }),

  listRevisions: (namespace: string, environment: string, key: string, signal?: AbortSignal) =>
    client.listRevisions({ namespace, environment, key }, { signal }),

  getRevision: (
    namespace: string,
    environment: string,
    key: string,
    version: number,
    signal?: AbortSignal,
  ) => client.getRevision({ namespace, environment, key, version }, { signal }),

  rollback: (
    namespace: string,
    environment: string,
    key: string,
    version: number,
    comment = "",
    signal?: AbortSignal,
  ) => client.rollback({ namespace, environment, key, version, comment }, { signal }),
};

export { ConfigFormat };
