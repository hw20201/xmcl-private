<template>
  <SettingCard :title="t('server.serversListTitle')" icon="dns">
    <SettingItemCheckbox
      :model-value="!!isServersListLinkedCache"
      :disabled="isServersListLinkedCache === undefined"
      :title="t('instance.useSharedServersList')"
      :description="t('instance.useSharedServersListDesc')"
      data-testid="use-shared-servers-list"
      @update:model-value="onToggleShared"
    />

    <v-divider />

    <div class="flex items-center gap-2 px-4 py-2">
      <span class="text-sm text-gray-400">
        {{ t('server.entryCount', { count: servers.length }) }}
      </span>
      <span v-if="hasPin" class="text-xs text-gray-500">
        · {{ t('server.pinnedHeader', { name: pinName }) }}
      </span>
      <div class="flex-grow" />
      <v-btn
        v-if="hasPin && !isServerUpstream"
        size="small"
        variant="text"
        color="primary"
        prepend-icon="cloud_sync"
        v-shared-tooltip="() => t('server.useAsUpstreamHint')"
        data-testid="bind-server-upstream"
        @click="bindAsUpstream"
      >
        {{ t('server.bindUpstream') }}
      </v-btn>
      <v-btn
        v-else-if="isServerUpstream"
        size="small"
        variant="text"
        color="warning"
        prepend-icon="cloud_off"
        v-shared-tooltip="() => t('server.boundUpstreamHint')"
        data-testid="unbind-server-upstream"
        @click="unbindUpstream"
      >
        {{ t('server.unbindUpstream') }}
      </v-btn>
      <v-btn
        v-if="servers.length > 0"
        icon
        size="small"
        variant="text"
        :loading="refreshing"
        v-shared-tooltip="() => t('shared.refresh')"
        :aria-label="t('shared.refresh')"
        data-testid="refresh-all-servers"
        @click="refreshAll"
      >
        <v-icon size="18">refresh</v-icon>
      </v-btn>
      <v-btn
        color="primary"
        variant="tonal"
        size="small"
        prepend-icon="add"
        data-testid="add-server-button"
        @click="onAdd"
      >
        {{ t('shared.add') }}
      </v-btn>
    </div>

    <div v-if="servers.length === 0" class="px-4 py-8 text-center text-gray-500 text-sm">
      {{ t('server.emptyHint') }}
    </div>

    <div v-else class="flex flex-col py-1">
      <BaseSettingServerItem
        v-for="(s, i) in servers"
        :key="`${s.ip}-${s.name}-${i}`"
        :server="s"
        :pinned="isRowPinned(s)"
        :refresh-token="refreshToken"
        @pin="togglePin(s)"
        @edit="onEdit(s)"
        @remove="onRemove(s, i)"
        @refreshed="onItemRefreshed"
      />
    </div>

    <div
      v-if="hasPin"
      class="px-4 pt-2 pb-4 flex items-center justify-between gap-2"
    >
      <span class="text-xs text-gray-500">{{ t('server.launchTargetHint') }}</span>
      <div class="flex items-center gap-1">
        <v-btn
          v-if="relayApi"
          size="x-small"
          variant="text"
          color="primary"
          prepend-icon="lan"
          :disabled="privateConnecting || privateResetting"
          :loading="privateConnecting"
          data-testid="launch-private-route"
          @click="openPrivateRoute"
        >
          {{ t('server.privateRoute') }}
        </v-btn>
        <v-btn
          v-if="yltpApi"
          size="x-small"
          variant="text"
          color="primary"
          prepend-icon="vpn_key"
          :disabled="yltpConnecting"
          :loading="yltpConnecting"
          data-testid="launch-yltp-route"
          @click="openYltpRoute"
        >
          {{ t('server.yltpRoute') }}
        </v-btn>
        <v-btn
          size="x-small"
          variant="text"
          color="grey"
          prepend-icon="rocket_launch"
          data-testid="launch-target-client"
          @click="unpin"
        >
          {{ t('server.launchClient') }}
        </v-btn>
      </div>
    </div>

    <div
      v-if="privateRelay?.active"
      class="px-4 pb-3 flex items-center justify-between gap-2"
    >
      <span class="text-xs" :class="privateRelay.connecting || privateError ? 'text-warning' : 'text-green-500'">
        {{ privateRelay.connecting ? t('server.privateRoutePreparing') : t('server.privateRouteActive', { host: privateRelay.host, port: privateRelay.port }) }}
      </span>
      <v-btn
        size="x-small"
        variant="text"
        color="error"
        data-testid="stop-private-route"
        @click="stopPrivateRoute"
      >
        {{ t('server.privateRouteStop') }}
      </v-btn>
    </div>
    <p v-if="privateError && !privateRouteDialog" class="px-4 pb-3 text-sm text-error" role="alert" data-testid="private-route-error">
      {{ privateError }}
    </p>

    <div
      v-if="yltpStatus?.active"
      class="px-4 pb-3 flex items-center justify-between gap-2"
      data-testid="yltp-route-status"
    >
      <span class="text-xs" :class="yltpError ? 'text-warning' : 'text-green-500'">
        {{ yltpStatus.connecting ? t('server.privateRoutePreparing') : t('server.yltpReady', { role: yltpStatus.role, endpoint: yltpStatus.endpoint || `127.0.0.1:${yltpStatus.localPort}` }) }}
      </span>
      <v-btn
        size="x-small"
        variant="text"
        color="error"
        data-testid="stop-yltp-route"
        @click="stopYltp"
      >
        {{ t('server.yltpStop') }}
      </v-btn>
    </div>
    <p v-if="yltpError && !yltpDialog" class="px-4 pb-3 text-sm text-error" role="alert" data-testid="yltp-route-error">
      {{ yltpError }}
    </p>
  </SettingCard>

  <v-dialog v-model="linkModel" width="440">
    <v-card>
      <v-card-item>
        <template #prepend>
          <v-avatar color="primary" variant="tonal">
            <v-icon>link</v-icon>
          </v-avatar>
        </template>
        <v-card-title class="text-base font-medium">
          {{ t('instance.linkFileTitle', { file: 'servers.dat' }) }}
        </v-card-title>
      </v-card-item>
      <v-card-text class="pt-0 text-sm opacity-80">
        {{ t('instance.linkFileDesc', { file: 'servers.dat' }) }}
      </v-card-text>
      <v-card-actions class="px-4 pb-4">
        <v-btn variant="text" @click="cancelLink">
          {{ t('shared.cancel') }}
        </v-btn>
        <v-spacer />
        <v-btn
          color="primary"
          variant="flat"
          rounded="pill"
          prepend-icon="link"
          @click="confirmLink"
        >
          {{ t('shared.yes') }}
        </v-btn>
      </v-card-actions>
    </v-card>
  </v-dialog>

  <v-dialog v-model="privateRouteDialog" width="480" scrollable :persistent="privateConnecting || privateResetting">
    <v-card>
      <v-card-item>
        <template #prepend>
          <v-avatar color="primary" variant="tonal">
            <v-icon>lan</v-icon>
          </v-avatar>
        </template>
        <v-card-title class="text-base font-medium">
          {{ t('server.privateRouteTitle') }}
        </v-card-title>
      </v-card-item>
      <v-card-text class="pt-0">
        <p class="mb-4 text-sm opacity-80">{{ t('server.privateRouteHint') }}</p>
        <v-text-field
          v-model="privateHost"
          :label="t('server.privateRouteHost')"
          :disabled="privateConnecting || privateResetting"
          autocomplete="off"
          data-testid="private-route-host"
        />
        <v-text-field
          v-model="privatePort"
          type="number"
          min="1"
          max="65535"
          :label="t('server.port')"
          :disabled="privateConnecting || privateResetting"
          data-testid="private-route-port"
        />
        <v-text-field
          v-model="privateAuthKey"
          type="password"
          :label="t('server.privateRouteAuthKey')"
          :hint="t('server.privateRouteAuthKeyHint')"
          persistent-hint
          :disabled="privateConnecting || privateResetting"
          autocomplete="new-password"
          data-testid="private-route-auth-key"
        />
        <div v-if="privateAuthRequired" class="mb-2 flex items-center gap-2">
          <p class="flex-grow text-sm text-primary">
            {{ t('server.privateRouteAuth') }}
          </p>
          <v-btn
            size="x-small"
            variant="text"
            color="primary"
            :disabled="!privateAuthUrl"
            data-testid="reopen-private-route-auth"
            @click="reopenPrivateAuth"
          >
            {{ t('server.privateRouteReopenAuth') }}
          </v-btn>
          <v-btn
            size="x-small"
            variant="text"
            color="error"
            data-testid="reset-private-route-auth"
            @click="resetPrivateDialog = true"
          >
            {{ t('server.privateRouteResetAuth') }}
          </v-btn>
        </div>
        <p v-if="privateError" class="text-sm text-error" role="alert">
          {{ privateError }}
        </p>
      </v-card-text>
      <v-card-actions class="px-4 pb-4">
        <v-btn variant="text" :disabled="privateResetting" @click="cancelPrivateRoute">
          {{ privateConnecting ? t('shared.cancel') : t('shared.close') }}
        </v-btn>
        <v-spacer />
        <v-btn
          color="primary"
          variant="flat"
          rounded="pill"
          prepend-icon="lan"
          :loading="privateConnecting"
          :disabled="!privateHost.trim() || !isValidPort || privateConnecting || privateResetting"
          data-testid="connect-private-route"
          @click="connectPrivateRoute"
        >
          {{ privateConnecting ? t('server.privateRouteWaiting') : t('server.privateRouteConnect') }}
        </v-btn>
      </v-card-actions>
    </v-card>
  </v-dialog>

  <v-dialog v-model="resetPrivateDialog" width="480">
    <v-card>
      <v-card-item>
        <template #prepend>
          <v-avatar color="error" variant="tonal">
            <v-icon>key_off</v-icon>
          </v-avatar>
        </template>
        <v-card-title class="text-base font-medium">
          {{ t('server.privateRouteResetTitle') }}
        </v-card-title>
      </v-card-item>
      <v-card-text class="pt-0 text-sm opacity-80">
        {{ t('server.privateRouteResetHint') }}
      </v-card-text>
      <v-card-actions class="px-4 pb-4">
        <v-btn variant="text" @click="resetPrivateDialog = false">
          {{ t('shared.cancel') }}
        </v-btn>
        <v-spacer />
        <v-btn
          color="error"
          variant="flat"
          rounded="pill"
          prepend-icon="key_off"
          data-testid="confirm-reset-private-route"
          @click="resetPrivateIdentity"
        >
          {{ t('server.privateRouteResetConfirm') }}
        </v-btn>
      </v-card-actions>
    </v-card>
  </v-dialog>

  <v-dialog v-model="yltpDialog" width="520" scrollable :persistent="yltpConnecting">
    <v-card>
      <v-card-item>
        <template #prepend>
          <v-avatar color="primary" variant="tonal">
            <v-icon>vpn_key</v-icon>
          </v-avatar>
        </template>
        <v-card-title class="text-base font-medium">
          {{ t('server.yltpTitle') }}
        </v-card-title>
      </v-card-item>
      <v-card-text class="pt-0">
        <p class="mb-4 text-sm opacity-80">{{ t('server.yltpHint') }}</p>
        <div class="mb-4 flex items-center gap-2">
          <span class="text-sm">{{ t('server.yltpRole') }}</span>
          <v-btn-toggle v-model="yltpRole" mandatory density="compact" variant="tonal" divided>
            <v-btn value="client" size="small" data-testid="yltp-role-client">{{ t('server.yltpClientRole') }}</v-btn>
            <v-btn value="server" size="small" data-testid="yltp-role-server">{{ t('server.yltpServerRole') }}</v-btn>
          </v-btn-toggle>
        </div>
        <template v-if="yltpRole === 'client'">
          <v-text-field v-model="yltpServerHost" :label="t('server.yltpServerHost')" :disabled="yltpConnecting" autocomplete="off" data-testid="yltp-server-host" />
          <div class="flex gap-2">
            <v-text-field v-model="yltpServerPort" type="number" min="1" max="65535" :label="t('server.yltpServerPort')" :disabled="yltpConnecting" />
            <v-text-field v-model="yltpLocalPort" type="number" min="1" max="65535" :label="t('server.yltpLocalPort')" :disabled="yltpConnecting" />
          </div>
          <div class="flex gap-2">
            <v-text-field v-model="yltpPortStart" type="number" min="1" max="65535" :label="t('server.yltpPortStart')" :disabled="yltpConnecting" />
            <v-text-field v-model="yltpPortEnd" type="number" min="1" max="65535" :label="t('server.yltpPortEnd')" :disabled="yltpConnecting" />
            <v-text-field v-model="yltpUpMbps" type="number" min="1" max="1000" :label="t('server.yltpUpMbps')" :disabled="yltpConnecting" />
          </div>
        </template>
        <template v-else>
          <v-text-field v-model="yltpListen" :label="t('server.yltpListen')" :disabled="yltpConnecting" autocomplete="off" data-testid="yltp-listen" />
          <div class="flex gap-2">
            <v-text-field v-model="yltpTargetHost" :label="t('server.yltpTarget')" :disabled="yltpConnecting" autocomplete="off" />
            <v-text-field v-model="yltpTargetPort" type="number" min="1" max="65535" :label="t('server.port')" :disabled="yltpConnecting" />
          </div>
          <p class="mb-2 text-xs text-medium-emphasis">{{ t('server.yltpServerAlreadyRunningHint') }}</p>
        </template>
        <v-text-field
          v-model="yltpKey"
          type="password"
          :label="t('server.yltpKey')"
          :hint="t('server.yltpSecureStorageHint')"
          persistent-hint
          :disabled="yltpConnecting"
          autocomplete="new-password"
          data-testid="yltp-key"
        />
        <v-checkbox v-model="yltpRememberKey" :label="t('server.yltpRememberKey')" density="compact" hide-details :disabled="yltpConnecting" />
        <p v-if="yltpError" class="mt-2 text-sm text-error" role="alert">{{ yltpError }}</p>
      </v-card-text>
      <v-card-actions class="px-4 pb-4">
        <v-btn variant="text" :disabled="yltpConnecting" @click="cancelYltpRoute">
          {{ yltpConnecting ? t('shared.cancel') : t('shared.close') }}
        </v-btn>
        <v-spacer />
        <v-btn
          color="primary"
          variant="flat"
          rounded="pill"
          prepend-icon="vpn_key"
          :loading="yltpConnecting"
          :disabled="yltpConnecting"
          data-testid="start-yltp-route"
          @click="startYltp"
        >
          {{ yltpRole === 'client' ? t('server.yltpStartClient') : t('server.yltpStartServer') }}
        </v-btn>
      </v-card-actions>
    </v-card>
  </v-dialog>
</template>

<script lang="ts" setup>
import SettingCard from '@/components/SettingCard.vue'
import SettingItemCheckbox from '@/components/SettingItemCheckbox.vue'
import BaseSettingServerItem from './BaseSettingServerItem.vue'
import { useService } from '@/composables'
import { useDialog } from '@/composables/dialog'
import { useSimpleDialog } from '@/composables/dialog'
import { kInstance } from '@/composables/instance'
import { kInstanceLaunch } from '@/composables/instanceLaunch'
import { kInstanceServerInfo } from '@/composables/instanceServerInfo'
import { connectPrivateServer, connectYltpServer, relayApi, yltpApi, useServerRoutes } from '@/composables/serverRoutes'
import { vSharedTooltip } from '@/directives/sharedTooltip'
import { injection } from '@/util/inject'
import { InstanceServerInfoServiceKey, InstanceServiceKey, parseServerAddress, ServerInfoWithStatus } from '@xmcl/runtime-api'
import useSWRV from 'swrv'
import { watch } from 'vue'

const { t } = useI18n()
const { instance } = injection(kInstance)
const { launch } = injection(kInstanceLaunch)
const { servers, removeServer } = injection(kInstanceServerInfo)
const { editInstance } = useService(InstanceServiceKey)
const { isLinked: isServersListLinked, link: linkServersList, unlink: unlinkServersList } = useService(InstanceServerInfoServiceKey)
const { show: showEditDialog, isShown: editingServer } = useDialog('instance-server-edit')

const { path } = injection(kInstance)
const { setPrivate } = useServerRoutes()
const privateRouteDialog = ref(false)
const privateHost = ref('')
const privatePort = ref('25565')
const privateAuthKey = ref('')
watch(privateRouteDialog, (open) => {
  if (!open) privateAuthKey.value = ''
})
const privateConnecting = ref(false)
const privateAuthRequired = ref(false)
const privateAuthUrl = ref('')
const resetPrivateDialog = ref(false)
const privateResetting = ref(false)
const privateError = ref('')
const privateRelay = ref<Awaited<ReturnType<typeof tailscaleRelay.status>> | undefined>(undefined)
const isValidPort = computed(() => {
  const port = Number(privatePort.value)
  return Number.isInteger(port) && port >= 1 && port <= 65535
})

function openPrivateRoute() {
  const pending = privateRelay.value?.connecting ? privateRelay.value : undefined
  const server = pending ?? instance.value?.server
  if (!server?.host || privateConnecting.value || privateResetting.value) return
  privateHost.value = server.host
  privatePort.value = String(server.port ?? 25565)
  privateAuthKey.value = ''
  privateAuthUrl.value = pending?.authUrl ?? ''
  privateAuthRequired.value = !!privateAuthUrl.value
  privateError.value = pending?.error ?? ''
  privateRouteDialog.value = true
}

let privateAttempt = 0
let privateStateRevision = 0

async function connectPrivateRoute() {
  if (!relayApi || privateConnecting.value || privateResetting.value || !isValidPort.value) return
  const attempt = ++privateAttempt
  privateConnecting.value = true
  privateAuthRequired.value = false
  privateError.value = ''
  try {
    const pendingRelay = connectPrivateServer({ host: privateHost.value.trim(), port: Number(privatePort.value) }, privateAuthKey.value)
    privateAuthKey.value = ''
    const server = await pendingRelay
    if (attempt !== privateAttempt) return
    privateRouteDialog.value = false
    await launch('client', { server })
  } catch (error) {
    if (attempt !== privateAttempt) return
    const message = error instanceof Error ? error.message : String(error)
    if (!/connection was stopped/i.test(message)) {
      privateError.value = message
      privateRouteDialog.value = true
    }
  } finally {
    if (attempt === privateAttempt) {
      privateAuthKey.value = ''
      privateConnecting.value = false
    }
  }
}

async function cancelPrivateRoute() {
  const connecting = privateConnecting.value
  privateAttempt++
  privateConnecting.value = false
  privateAuthKey.value = ''
  privateRouteDialog.value = false
  privateAuthRequired.value = false
  privateAuthUrl.value = ''
  privateError.value = ''
  if (connecting) await stopPrivateRoute()
}

async function stopPrivateRoute() {
  const attempt = ++privateAttempt
  privateConnecting.value = false
  privateAuthRequired.value = false
  privateAuthUrl.value = ''
  try {
    await relayApi?.stop()
    // The state event is authoritative; a delayed stop reply can follow a new connection.
  } catch (error) {
    if (attempt === privateAttempt) privateError.value = error instanceof Error ? error.message : String(error)
  }
}

async function reopenPrivateAuth() {
  const opened = await relayApi?.openAuth()
  if (!opened) {
    privateAuthRequired.value = false
    privateAuthUrl.value = ''
    privateError.value = t('server.privateRouteAuthUnavailable')
  }
}

async function resetPrivateIdentity() {
  if (!relayApi || privateResetting.value) return
  resetPrivateDialog.value = false
  const attempt = ++privateAttempt
  const revision = privateStateRevision
  privateResetting.value = true
  privateConnecting.value = false
  privateAuthRequired.value = false
  privateAuthUrl.value = ''
  privateError.value = ''
  try {
    const status = await relayApi.reset()
    if (attempt === privateAttempt && revision === privateStateRevision) applyPrivateState(status)
  } catch (error) {
    if (attempt === privateAttempt) privateError.value = error instanceof Error ? error.message : String(error)
  } finally {
    privateResetting.value = false
  }
}

function applyPrivateState(status: Awaited<ReturnType<typeof tailscaleRelay.status>>) {
  privateRelay.value = status.active ? status : undefined
  privateError.value = status.error ?? ''
  privateAuthUrl.value = status.active && status.connecting ? status.authUrl ?? '' : ''
  privateAuthRequired.value = !!privateAuthUrl.value
  if (privateAuthRequired.value && !editingServer.value) {
    privateHost.value = status.host ?? ''
    privatePort.value = String(status.port ?? 25565)
    privateRouteDialog.value = true
  }
}

const removeStateListener = relayApi?.onState((status) => {
  privateStateRevision++
  applyPrivateState(status)
})
onMounted(() => {
  const revision = privateStateRevision
  relayApi?.status().then((status) => {
    if (revision === privateStateRevision) applyPrivateState(status)
  }).catch(() => undefined)
})
onUnmounted(() => {
  privateAttempt++
  privateAuthKey.value = ''
  removeStateListener?.()
})

const yltpDialog = ref(false)
const yltpRole = ref<'client' | 'server'>('client')
const yltpServerHost = ref('k7m4q9.wuh30617.dpdns.org')
const yltpServerPort = ref('39565')
const yltpPortStart = ref('39500')
const yltpPortEnd = ref('39599')
const yltpLocalPort = ref('25566')
const yltpUpMbps = ref('4')
const yltpListen = ref(':39565')
const yltpTargetHost = ref('127.0.0.1')
const yltpTargetPort = ref('25565')
const yltpKey = ref('')
const yltpRememberKey = ref(false)
const yltpConnecting = ref(false)
const yltpError = ref('')
const yltpStatus = ref<Awaited<ReturnType<typeof yltpRelay.status>> | undefined>(undefined)
let yltpAttempt = 0

function openYltpRoute() {
  if (yltpConnecting.value) return
  yltpKey.value = ''
  yltpError.value = yltpStatus.value?.error ?? ''
  yltpDialog.value = true
}

function applyYltpState(status: Awaited<ReturnType<typeof yltpRelay.status>>) {
  yltpStatus.value = status.active ? status : undefined
  yltpError.value = status.error ?? ''
}

async function startYltp() {
  if (!yltpApi || yltpConnecting.value) return
  const attempt = ++yltpAttempt
  yltpConnecting.value = true
  yltpError.value = ''
  try {
    if (yltpRole.value === 'client') {
      const server = await connectYltpServer({
        serverHost: yltpServerHost.value.trim(),
        serverPort: Number(yltpServerPort.value),
        localPort: Number(yltpLocalPort.value),
        portStart: Number(yltpPortStart.value),
        portEnd: Number(yltpPortEnd.value),
        upMbps: Number(yltpUpMbps.value),
      }, yltpKey.value, yltpRememberKey.value)
      if (attempt !== yltpAttempt) return
      yltpDialog.value = false
      await launch('client', { server })
    } else {
      const status = await yltpApi.start({
        role: 'server',
        listen: yltpListen.value.trim(),
        target: `${yltpTargetHost.value.trim()}:${yltpTargetPort.value.trim()}`,
        ...(yltpKey.value.trim() ? { key: yltpKey.value.trim() } : {}),
        rememberKey: yltpRememberKey.value,
      })
      if (attempt !== yltpAttempt) return
      if (!status.active) throw new Error('YLTP server relay is not ready')
      yltpDialog.value = false
    }
  } catch (error) {
    if (attempt === yltpAttempt) {
      yltpError.value = error instanceof Error ? error.message : String(error)
      yltpDialog.value = true
    }
  } finally {
    yltpKey.value = ''
    if (attempt === yltpAttempt) yltpConnecting.value = false
  }
}

async function cancelYltpRoute() {
  const connecting = yltpConnecting.value
  yltpAttempt++
  yltpConnecting.value = false
  yltpKey.value = ''
  yltpDialog.value = false
  yltpError.value = ''
  if (connecting) await stopYltp()
}

async function stopYltp() {
  yltpAttempt++
  yltpConnecting.value = false
  try {
    await yltpApi?.stop()
  } catch (error) {
    yltpError.value = error instanceof Error ? error.message : String(error)
  }
}

const removeYltpStateListener = yltpApi?.onState(applyYltpState)
onMounted(() => {
  yltpApi?.status().then(applyYltpState).catch(() => undefined)
})
onUnmounted(() => {
  yltpAttempt++
  yltpKey.value = ''
  removeYltpStateListener?.()
})

const { data: isServersListLinkedCache, mutate: mutateServersLinked } = useSWRV(
  computed(() => `${path.value}/servers.dat/linked`),
  (key) => isServersListLinked(key.substring(0, key.indexOf('/servers.dat'))),
)
const { model: linkModel, show: showLinkConfirm, confirm: confirmLink, cancel: cancelLink } = useSimpleDialog<'servers.dat'>(
  () => {
    if (!instance.value) return
    linkServersList(instance.value.path).then(() => mutateServersLinked())
  },
)
function onToggleShared(next: boolean) {
  if (!instance.value) return
  if (next) {
    showLinkConfirm('servers.dat')
  } else {
    unlinkServersList(instance.value.path).then(() => mutateServersLinked())
  }
}

const hasPin = computed(() => !!instance.value?.server?.host)
const pinName = computed(() => instance.value?.server?.name || instance.value?.server?.host || '')
const isServerUpstream = computed(() => instance.value?.upstream?.type === 'server')

// Bulk "refresh all" (Minecraft-style single button). Bumping the token makes
// every row re-ping; each reports back via `refreshed` so we can clear the
// aggregate spinner once the last one settles.
const refreshToken = ref(0)
const pendingRefresh = ref(0)
const refreshing = computed(() => pendingRefresh.value > 0)
function refreshAll() {
  if (refreshing.value || servers.value.length === 0) return
  pendingRefresh.value = servers.value.length
  refreshToken.value++
}
function onItemRefreshed() {
  if (pendingRefresh.value > 0) pendingRefresh.value--
}

function isRowPinned(s: ServerInfoWithStatus) {
  const pin = instance.value?.server
  if (!pin) return false
  const parsed = parseServerAddress(s.ip) ?? { host: '' }
  if (parsed.host !== pin.host) return false
  if ((parsed.port ?? 25565) !== (pin.port ?? 25565)) return false
  if (pin.name !== undefined && s.name && pin.name !== s.name) return false
  return true
}

async function togglePin(s: ServerInfoWithStatus) {
  if (!instance.value) return
  if (isRowPinned(s)) {
    await editInstance({ instancePath: instance.value.path, server: null })
    return
  }
  const parsed = parseServerAddress(s.ip) ?? { host: '' }
  if (!parsed.host) return
  await editInstance({
    instancePath: instance.value.path,
    server: { host: parsed.host, port: parsed.port, name: s.name || undefined },
  })
}

async function unpin() {
  if (!instance.value) return
  await editInstance({ instancePath: instance.value.path, server: null })
}

function onAdd() {
  if (!instance.value) return
  showEditDialog({ instancePath: instance.value.path })
}

function onEdit(s: ServerInfoWithStatus) {
  if (!instance.value) return
  showEditDialog({
    instancePath: instance.value.path,
    server: { ip: s.ip, name: s.name, icon: s.icon, acceptTextures: s.acceptTextures as 0 | 1 },
  })
}

async function onRemove(s: ServerInfoWithStatus, index: number) {
  if (!instance.value) return
  const parsed = parseServerAddress(s.ip) ?? { host: '' }
  const instancePath = instance.value.path
  if (parsed.host && isRowPinned(s)) {
    await editInstance({ instancePath: instance.value.path, server: null })
  }
  await removeServer({
    instancePath,
    host: parsed.host,
    port: parsed.port,
    name: s.name || undefined,
    // Always send the array index too. The runtime prefers it over the
    // (host, port, name) lookup, which is what lets us delete corrupt rows
    // that have an empty `ip`.
    index,
  })
  setPrivate(instancePath, parsed, false)
}

async function bindAsUpstream() {
  if (!instance.value?.server) return
  const s = instance.value.server
  await editInstance({
    instancePath: instance.value.path,
    upstream: { type: 'server', host: s.host, port: s.port, name: s.name },
  })
}

async function unbindUpstream() {
  if (!instance.value) return
  await editInstance({ instancePath: instance.value.path, upstream: undefined })
}
</script>
