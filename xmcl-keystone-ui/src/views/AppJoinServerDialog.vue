<template>
  <v-dialog v-model="isShown" width="520" scrollable :persistent="busy">
    <v-card class="rounded-xl overflow-hidden" data-testid="instance-server-edit-dialog">
      <!-- Header -->
      <div class="server-edit__header shrink-0 px-5 border-b server-edit__divider bg-[rgba(var(--v-theme-on-surface),0.04)]">
        <div class="flex items-center gap-3">
          <v-icon size="24" color="primary">dns</v-icon>
          <h3 class="text-lg font-semibold ma-0">
            {{ isEdit ? t('server.editServer') : t('server.addServer') }}
          </h3>
        </div>
      </div>

      <!-- Content -->
      <v-card-text class="px-5 py-4 custom-scrollbar">
        <v-btn-toggle
          v-model="network"
          mandatory
          divided
          variant="outlined"
          color="primary"
          class="w-full mb-4"
          density="comfortable"
          :disabled="busy"
          :aria-label="t('server.networkType')"
        >
          <v-btn class="flex-1" value="public" prepend-icon="public" data-testid="server-network-public">
            {{ t('server.publicNetwork') }}
          </v-btn>
          <v-btn class="flex-1" value="private" prepend-icon="lan" data-testid="server-network-private">
            {{ t('server.privateNetwork') }} · Tailscale
          </v-btn>
        </v-btn-toggle>
        <!-- Server info preview -->
        <div
          v-if="!privateRoute && serverRef.host"
          class="mb-4 p-3 rounded-lg border server-edit__divider bg-[rgba(var(--v-theme-on-surface),0.04)]"
        >
          <div class="flex items-center gap-3">
            <img
              v-if="status.favicon"
              :src="status.favicon"
              class="w-10 h-10 rounded"
            />
            <v-icon v-else icon="dns" size="24" color="primary" />
            <div class="flex-1 min-w-0">
              <div class="text-sm font-medium truncate">
                {{ serverName || serverHost }}
              </div>
              <div class="text-xs text-medium-emphasis">
                {{ serverRef.host }}:{{ serverRef.port ?? 25565 }}
              </div>
            </div>
            <div class="text-right">
              <div class="text-sm text-medium-emphasis">
                {{ status.players.online }}/{{ status.players.max }}
              </div>
              <div class="text-xs text-disabled">{{ status.ping }}ms</div>
            </div>
          </div>
          <div
            v-if="status.description"
            class="mt-2 pt-2 border-t server-edit__divider"
          >
            <text-component
              :source="
                typeof status.description === 'string'
                  ? { text: status.description }
                  : status.description
              "
              class="text-xs"
            />
          </div>
        </div>

        <!-- Server name input -->
        <v-text-field
          v-model="serverName"
          :disabled="busy"
          :label="t('server.serverName')"
          :hint="privateRoute ? undefined : t('server.nameHint')"
          :hide-details="privateRoute"
          persistent-hint
          variant="outlined"
          density="compact"
          data-testid="instance-server-edit-name"
          class="mb-3"
        />

        <!-- Server host and port inputs -->
        <div class="flex gap-3 mb-3">
          <v-text-field
            v-model="serverHost"
            :disabled="busy"
            :label="privateRoute ? t('server.privateRouteHost') : t('server.address')"
            :hint="privateRoute ? t('server.privateAddressHint') : t('server.addressHint')"
            :error-messages="invalidHost ? t('server.privateInvalidHost') : ''"
            persistent-hint
            variant="outlined"
            density="compact"
            data-testid="instance-server-edit-host"
            class="flex-1"
            @keydown.enter="!privateRoute && refresh()"
          />
          <v-text-field
            v-model.number="serverPort"
            :placeholder="String(parsed.port ?? 25565)"
            persistent-placeholder
            :disabled="busy"
            :error="invalidPort"
            :label="t('server.port')"
            type="number"
            :min="1"
            :max="65535"
            variant="outlined"
            density="compact"
            data-testid="instance-server-edit-port"
            class="max-w-[100px]"
            @keydown.enter="!privateRoute && refresh()"
          />
        </div>

        <p v-if="invalidPort" role="alert" class="mb-2 text-sm text-error">{{ t('server.invalidPort') }}</p>
        <template v-if="privateRoute">
          <v-text-field
            v-model="authKey"
            type="password"
            autocomplete="new-password"
            :label="t('server.privateKey')"
            :hint="t('server.privateKeyHint')"
            persistent-hint
            variant="outlined"
            density="compact"
            :disabled="busy || !relayApi"
            data-testid="server-network-auth-key"
            @keydown.enter="onSave(true)"
          />
          <p v-if="!relayApi" role="alert" class="text-sm text-error">{{ t('server.privateUnavailable') }}</p>
          <div v-else-if="connecting" role="status" class="mt-2 text-sm text-primary">
            {{ authRequired ? t('server.privateRouteAuth') : t('server.privateRoutePreparing') }}
            <v-btn v-if="authRequired" size="small" variant="text" @click="reopenAuth">
              {{ t('server.privateRouteReopenAuth') }}
            </v-btn>
          </div>
        </template>
        <p v-if="error" role="alert" class="mt-2 text-sm text-error">{{ error }}</p>
        <v-checkbox
          v-model="pinAfterSave"
          :disabled="busy"
          :label="t('server.pinAfterSave')"
          density="compact"
          hide-details
          data-testid="instance-server-edit-pin"
        />
      </v-card-text>

      <!-- Actions -->
      <div class="shrink-0 px-5 py-3 border-t server-edit__divider bg-[rgba(var(--v-theme-on-surface),0.04)]">
        <div class="flex items-center justify-between">
          <v-btn
            v-if="!privateRoute"
            variant="text"
            size="small"
            :disabled="busy || invalidPort"
            :loading="pinging"
            @click="refresh"
          >
            <v-icon start size="18">refresh</v-icon>
            {{ t('shared.refresh') }}
          </v-btn>
          <v-spacer />
          <div class="flex items-center gap-2">
            <v-btn
              v-if="isEdit"
              :disabled="busy"
              variant="text"
              size="small"
              color="error"
              data-testid="instance-server-edit-remove"
              @click="onRemove"
            >
              <v-icon start size="18">delete</v-icon>
              {{ t('shared.remove') }}
            </v-btn>
            <v-btn
              variant="text"
              size="small"
              :disabled="saving"
              @click="onCancel"
            >
              {{ t('shared.cancel') }}
            </v-btn>
            <v-btn
              v-if="!privateRoute || !authKey.trim()"
              color="primary"
              :variant="privateRoute ? 'text' : 'flat'"
              size="small"
              :disabled="!canSave"
              data-testid="instance-server-edit-save"
              @click="onSave(false)"
            >
              {{ t('shared.save') }}
            </v-btn>
            <v-btn
              v-if="privateRoute"
              color="primary"
              variant="flat"
              size="small"
              prepend-icon="sports_esports"
              :loading="connecting"
              :disabled="!canSave || launching"
              data-testid="server-network-join"
              @click="onSave(true)"
            >
              {{ t('server.saveAndJoin') }}
            </v-btn>
          </div>
        </div>
      </div>
    </v-card>
  </v-dialog>
</template>

<script lang="ts" setup>
import TextComponent from '@/components/TextComponent'
import { useDialog } from '../composables/dialog'
import { kInstance } from '../composables/instance'
import { kInstanceLaunch } from '../composables/instanceLaunch'
import { useNotifier } from '../composables/notifier'
import { connectPrivateServer, isTailscaleHost, PrivateRouteError, relayApi, useServerRoutes } from '../composables/serverRoutes'
import { getErrorMessage } from '../util/error'
import { useMinecraftProtocol } from '../composables/protocol'
import { useServerStatus } from '../composables/serverStatus'
import { useService } from '../composables/service'
import { injection } from '../util/inject'
import { InstanceServerInfoServiceKey, InstanceServiceKey, parseServerAddress } from '@xmcl/runtime-api'
import { ref, computed, onBeforeUnmount, watch } from 'vue'

/**
 * The "Edit instance server" dialog. Drives `servers.dat` for the given
 * instance — adding a new row or editing an existing one. The optional
 * "pin after save" checkbox also writes to `instance.server` so the next
 * launch joins it directly.
 *
 * Dialog parameter shape: {
 *   instancePath: string
 *   server?: { ip: string; name: string; icon?: string; acceptTextures?: 0|1 }
 *   onSaved?: () => void
 * }
 */

interface DialogParams {
  instancePath: string
  server?: { ip: string; name: string; icon?: string; acceptTextures?: 0 | 1 }
  onSaved?: () => void
}

const { t } = useI18n()
const { editInstance } = useService(InstanceServiceKey)
const { addServer, updateServer, removeServer } = useService(InstanceServerInfoServiceKey)

const { isShown, hide, parameter } = useDialog<DialogParams>('instance-server-edit')

const params = computed(() => parameter.value)
const isEdit = computed(() => !!params.value?.server)

const serverHost = ref('')
const serverPort = ref<number | ''>()
const serverName = ref('')
const pinAfterSave = ref(false)
// Snapshot of the original row used as the lookup key when editing.
const originalKey = ref<{ host: string; port?: number; name?: string } | null>(null)

const { instance } = injection(kInstance)
const { launch, launching } = injection(kInstanceLaunch)
const { notify } = useNotifier()
const { isPrivate, setPrivate } = useServerRoutes()
const network = ref<'public' | 'private'>('public')
const privateRoute = computed(() => network.value === 'private')
const authKey = ref('')
const authRequired = ref(false)
const error = ref('')
const connecting = ref(false)
const connectionController = shallowRef<AbortController>()
const saving = ref(false)
const busy = computed(() => connecting.value || saving.value)
const parsed = computed(() => parseServerAddress(serverHost.value) ?? { host: '', port: undefined })
const serverRef = computed(() => ({
  host: parsed.value.host.trim(),
  port: serverPort.value === '' || serverPort.value === undefined ? parsed.value.port : Number(serverPort.value),
}))
const invalidHost = computed(() => privateRoute.value && !!serverRef.value.host && !isTailscaleHost(serverRef.value.host))
const invalidPort = computed(() => {
  const port = serverRef.value.port ?? 25565
  return !Number.isInteger(port) || port < 1 || port > 65535
})
const canSave = computed(() => !busy.value && !!serverRef.value.host && !invalidPort.value && !invalidHost.value && (!privateRoute.value || !!relayApi))
const protocol = useMinecraftProtocol(computed(() => instance.value?.runtime.minecraft))
const { status, pinging, refresh } = useServerStatus(computed(() => privateRoute.value ? { host: '' } : serverRef.value), protocol)

watch(network, () => {
  authKey.value = ''
  error.value = ''
})
watch(isShown, (shown) => {
  authKey.value = ''
  if (!shown) return
  const p = params.value
  const original = p?.server && parseServerAddress(p.server.ip)
  originalKey.value = original ? { ...original, name: p?.server?.name || undefined } : null
  serverHost.value = original?.host ?? ''
  serverPort.value = original?.port
  serverName.value = p?.server?.name ?? ''
  network.value = p && original && isPrivate(p.instancePath, original) ? 'private' : 'public'
  pinAfterSave.value = !!originalKey.value && wasPinned(originalKey.value)
  error.value = ''
}, { immediate: true })

const removeListener = relayApi?.onState(status => {
  authRequired.value = connecting.value && status.connecting && !!status.authUrl
})
onBeforeUnmount(() => {
  removeListener?.()
  authKey.value = ''
  cancelConnection()
})

async function reopenAuth() {
  if (!await relayApi?.openAuth()) error.value = t('server.privateRouteAuthUnavailable')
}

function cancelConnection() {
  connectionController.value?.abort()
  connectionController.value = undefined
  connecting.value = false
}

function wasPinned(original: NonNullable<typeof originalKey.value>) {
  const pin = instance.value?.server
  return pin?.host === original.host && (pin.port ?? 25565) === (original.port ?? 25565) &&
    (!pin.name || !original.name || pin.name === original.name)
}

async function onSave(join: boolean) {
  const p = params.value
  if (!p?.instancePath || !canSave.value || (join && (!privateRoute.value || launching.value))) return
  const instancePath = p.instancePath
  const original = originalKey.value
  const server = { ...serverRef.value, name: serverName.value.trim() || serverRef.value.host }
  const usePrivate = privateRoute.value
  let localServer: { host: string; port: number } | undefined
  const previouslyPinned = original && wasPinned(original)
  error.value = ''
  if (join) {
    connecting.value = true
    authRequired.value = false
    const controller = new AbortController()
    connectionController.value = controller
    try {
      const pending = connectPrivateServer(server, authKey.value, controller.signal)
      authKey.value = ''
      localServer = await pending
      if (controller.signal.aborted || !connecting.value || !isShown.value || instancePath !== instance.value?.path) return
    } catch (e) {
      if (!controller.signal.aborted && connecting.value) {
        authRequired.value = false
        if (e instanceof PrivateRouteError) {
          error.value = e.code === 'identity_active' ? t('server.privateIdentityActive') : t('server.privateRouteBusy')
        } else {
          error.value = t('server.privateFailed')
        }
      }
      return
    } finally {
      authKey.value = ''
      if (connectionController.value === controller) {
        connectionController.value = undefined
        connecting.value = false
      }
    }
  }

  saving.value = true
  // The service publishes the new row before its promise resolves. Mark a
  // private destination before that publication to suppress direct pings.
  const previousRoute = isPrivate(instancePath, server)
  if (usePrivate) setPrivate(instancePath, server, true)
  try {
    if (original) {
      await updateServer({ instancePath, ...original, update: server })
    } else {
      await addServer({ instancePath, ...server })
    }
  } catch (e) {
    setPrivate(instancePath, server, previousRoute)
    error.value = getErrorMessage(e)
    saving.value = false
    return
  }
  if (original) setPrivate(instancePath, original, false)
  setPrivate(instancePath, server, usePrivate)
  if (pinAfterSave.value || previouslyPinned) {
    try {
      await editInstance({ instancePath, server: pinAfterSave.value ? server : null })
    } catch (e) {
      // The list was saved already. Retrying the pin must not insert a second row.
      notify({ level: 'error', title: getErrorMessage(e) })
    }
  }
  saving.value = false
  hide()
  p.onSaved?.()
  if (localServer && instancePath === instance.value?.path) {
    try {
      await launch('client', { server: localServer })
    } catch (e) {
      notify({ level: 'error', title: t('server.savedLaunchFailed'), body: getErrorMessage(e) })
    }
  }
}

async function onRemove() {
  const p = params.value
  const original = originalKey.value
  if (!p?.instancePath || !original || busy.value) return
  saving.value = true
  authKey.value = ''
  try {
    if (wasPinned(original)) await editInstance({ instancePath: p.instancePath, server: null })
    await removeServer({ instancePath: p.instancePath, ...original })
    setPrivate(p.instancePath, original, false)
    hide()
    p.onSaved?.()
  } catch (e) {
    error.value = getErrorMessage(e)
  } finally {
    saving.value = false
  }
}

function onCancel() {
  cancelConnection()
  hide()
}

</script>

<style scoped>
.server-edit__header {
  padding-block: 14px;
}
@media (max-height: 520px) {
  .server-edit__header { padding-block: 6px; }
  .v-card-text { padding-block: 10px !important; }
  .v-btn-toggle { margin-bottom: 10px !important; }
}
/* Theme-aware divider that adapts to light/dark, replacing the previous
   hardcoded #333 borders. */
.server-edit__divider {
  border-color: rgba(var(--v-border-color), var(--v-border-opacity)) !important;
}
</style>

