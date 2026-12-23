<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { CheckCircle2, FolderOpen, KeyRound, Loader2, Lock, Shield, XCircle } from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import { EngineType, ErrorCode, type SaveConnectionRequest, type TestConnectionResult } from '@/api/types'
import { useI18n } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { engineLabel, envColorHex, fileBaseName } from '@/utils/format'
import { buildHostKeyConfirmOptions } from '@/utils/sshChallenge'
import { defaultPortForEngine } from '@/utils/tableMeta'
import { AlertBanner } from '@/components/ui'
import BaseModal from './BaseModal.vue'

const connStore = useConnectionsStore()
const uiStore = useUiStore()
const wsStore = useWorkspaceStore()
const { t } = useI18n()

const form = reactive({
  id: '',
  name: '',
  driver: EngineType.EngineMySQL,
  envColor: 'default',
  readOnly: false,
  host: '127.0.0.1',
  port: 3306,
  username: 'root',
  password: '',
  updatePassword: true,
  defaultDatabase: '',
  filePath: '',
  // TLS
  tlsMode: 'disable',
  tlsCaCertPath: '',
  tlsCertPath: '',
  tlsKeyPath: '',
  // SSH Tunnel
  sshEnabled: false,
  sshHost: '',
  sshPort: 22,
  sshUsername: '',
  sshAuthMethod: 'password' as 'password' | 'key' | 'agent',
  sshPrivateKeyPath: '',
  sshSaveCredential: true,
  sshPassword: '',
  updateSshPassword: true,
  sshPassphrase: '',
  updateSshPassphrase: true,
  hasSavedSshPassword: false,
  hasSavedSshPassphrase: false,
  connectTimeoutS: 10,
  errorCharset: '',
})

const testing = ref(false)
const saving = ref(false)
const pickingFile = ref('')
const testResult = ref<TestConnectionResult | null>(null)
const formError = ref('')
const portFollowsDefault = ref(true)

function normalizeTlsMode(raw?: string): string {
  const mode = (raw || '').trim().toLowerCase()
  return mode || 'disable'
}

function defaultPortForDriverAndTls(driver: EngineType, tlsMode: string): number {
  if (driver === EngineType.EngineOracle && normalizeTlsMode(tlsMode) === 'verify-full') {
    return 2484
  }
  return defaultPortForEngine(driver)
}

const isSQLite = computed(() => form.driver === EngineType.EngineSQLite)
const isOracle = computed(() => form.driver === EngineType.EngineOracle)
const normalizedTlsMode = computed(() => normalizeTlsMode(form.tlsMode))
const isOracleUnsupportedTls = computed(
  () => isOracle.value && normalizedTlsMode.value !== 'disable' && normalizedTlsMode.value !== 'verify-full',
)
const showTLSCa = computed(() =>
  isOracle.value
    ? normalizedTlsMode.value === 'verify-full'
    : normalizedTlsMode.value === 'verify-ca' || normalizedTlsMode.value === 'verify-full',
)
const showTLSMtls = computed(() =>
  isOracle.value ? normalizedTlsMode.value === 'verify-full' : normalizedTlsMode.value !== 'disable',
)

const driverOptions: { value: EngineType; label: string }[] = [
  { value: EngineType.EngineMySQL, label: 'MySQL' },
  { value: EngineType.EnginePostgres, label: 'PostgreSQL' },
  { value: EngineType.EngineMariaDB, label: 'MariaDB' },
  { value: EngineType.EngineSQLite, label: 'SQLite' },
  { value: EngineType.EngineOracle, label: 'Oracle' },
]

const sshAuthOptions = computed<{ value: 'password' | 'key' | 'agent'; label: string }[]>(() => [
  { value: 'password', label: t('core.connModal.sshAuthPassword') },
  { value: 'key', label: t('core.connModal.sshAuthKey') },
  { value: 'agent', label: t('core.connModal.sshAuthAgent') },
])

function localizedEnvColorLabel(color: (typeof envColors)[number]): string {
  switch (color) {
    case 'red':
      return t('core.envColor.red')
    case 'amber':
      return t('core.envColor.amber')
    case 'green':
      return t('core.envColor.green')
    default:
      return t('core.envColor.default')
  }
}

let testSeq = 0
const testTargetKey = computed(() =>
  JSON.stringify([
    form.driver,
    form.host.trim(),
    Number(form.port) || 0,
    form.username.trim(),
    form.defaultDatabase.trim(),
    form.filePath.trim(),
    form.tlsMode,
    form.tlsCaCertPath.trim(),
    form.tlsCertPath.trim(),
    form.tlsKeyPath.trim(),
    form.sshEnabled,
    form.sshHost.trim(),
    Number(form.sshPort) || 0,
    form.sshUsername.trim(),
    form.sshAuthMethod,
    form.sshPrivateKeyPath.trim(),
    form.readOnly,
  ]),
)

watch(testTargetKey, () => {
  testSeq += 1
  testing.value = false
  testResult.value = null
})

watch(
  () => [uiStore.connectionModalOpen, uiStore.editingConnection] as const,
  ([open, editing]) => {
    if (!open) {
      testSeq += 1
      testing.value = false
      return
    }
    testSeq += 1
    testing.value = false
    testResult.value = null
    formError.value = ''
    if (editing) {
      const loadedTlsMode = normalizeTlsMode(editing.params.tls?.mode)
      portFollowsDefault.value = false
      form.id = editing.id
      form.name = editing.name
      form.driver = editing.driver
      form.envColor = editing.envColor || 'default'
      form.readOnly = editing.readOnly
      form.host = editing.params.host || '127.0.0.1'
      form.tlsMode = loadedTlsMode
      form.port = editing.params.port || defaultPortForDriverAndTls(editing.driver, loadedTlsMode) || 3306
      form.username = editing.params.username || ''
      form.password = ''
      form.updatePassword = false
      form.defaultDatabase = editing.params.defaultDatabase || ''
      form.filePath = editing.params.filePath || ''
      form.tlsCaCertPath = editing.params.tls?.caCertPath || ''
      form.tlsCertPath = editing.params.tls?.certPath || ''
      form.tlsKeyPath = editing.params.tls?.keyPath || ''

      const ssh = editing.params.ssh
      form.sshEnabled = Boolean(ssh?.enabled)
      form.sshHost = ssh?.host || ''
      form.sshPort = ssh?.port || 22
      form.sshUsername = ssh?.username || ''
      form.sshAuthMethod = (ssh?.authMethod as 'password' | 'key' | 'agent') || 'password'
      form.sshPrivateKeyPath = ssh?.privateKeyPath || ''
      form.sshSaveCredential = ssh?.enabled ? Boolean(ssh.saveCredential) : true
      form.sshPassword = ''
      form.updateSshPassword = false
      form.sshPassphrase = ''
      form.updateSshPassphrase = false
      form.hasSavedSshPassword = Boolean(editing.hasSshPassword)
      form.hasSavedSshPassphrase = Boolean(editing.hasSshPassphrase)

      form.connectTimeoutS = editing.params.connectTimeoutS || 10
      form.errorCharset = editing.params.errorCharset || ''
    } else {
      portFollowsDefault.value = true
      form.id = ''
      form.name = ''
      form.driver = EngineType.EngineMySQL
      form.envColor = 'default'
      form.readOnly = false
      form.host = '127.0.0.1'
      form.port = defaultPortForEngine(EngineType.EngineMySQL)
      form.username = 'root'
      form.password = ''
      form.updatePassword = true
      form.defaultDatabase = ''
      form.filePath = ''
      form.tlsMode = 'disable'
      form.tlsCaCertPath = ''
      form.tlsCertPath = ''
      form.tlsKeyPath = ''

      form.sshEnabled = false
      form.sshHost = ''
      form.sshPort = 22
      form.sshUsername = ''
      form.sshAuthMethod = 'password'
      form.sshPrivateKeyPath = ''
      form.sshSaveCredential = true
      form.sshPassword = ''
      form.updateSshPassword = true
      form.sshPassphrase = ''
      form.updateSshPassphrase = true
      form.hasSavedSshPassword = false
      form.hasSavedSshPassphrase = false

      form.connectTimeoutS = 10
      form.errorCharset = ''
    }
  },
  { immediate: true },
)

watch(
  () => form.tlsMode,
  (nextMode) => {
    if (form.id || !isOracle.value || !portFollowsDefault.value) return
    const normalized = normalizeTlsMode(nextMode)
    if (normalized === 'verify-full' && form.port === 1521) {
      form.port = 2484
    } else if (normalized === 'disable' && form.port === 2484) {
      form.port = 1521
    }
  },
)

function onDriverChange(drv: EngineType) {
  const prevDriver = form.driver
  const prevDefaultPort = defaultPortForDriverAndTls(prevDriver, form.tlsMode)
  form.driver = drv
  testResult.value = null
  formError.value = ''
  if (drv === EngineType.EngineSQLite) {
    form.sshEnabled = false
  }
  if (drv === EngineType.EngineOracle) {
    if (prevDriver !== EngineType.EngineOracle) {
      form.readOnly = true
    }
    const mode = normalizeTlsMode(form.tlsMode)
    if (mode !== 'disable' && mode !== 'verify-full') {
      form.tlsMode = 'disable'
    } else {
      form.tlsMode = mode
    }
    if (!form.id && (form.username === 'root' || form.username === 'postgres')) form.username = ''
  }
  if (!form.id) {
    const nextDefaultPort = defaultPortForDriverAndTls(drv, form.tlsMode)
    if (nextDefaultPort > 0 && ((portFollowsDefault.value && form.port === prevDefaultPort) || form.port === 0)) {
      form.port = nextDefaultPort
      portFollowsDefault.value = true
    }
    if (drv === EngineType.EnginePostgres && form.username === 'root') {
      form.username = 'postgres'
    } else if ((drv === EngineType.EngineMySQL || drv === EngineType.EngineMariaDB) && form.username === 'postgres') {
      form.username = 'root'
    }
  }
}

function validateTransportForm(): string {
  if (isOracleUnsupportedTls.value) {
    return t('core.connModal.errOracleTls')
  }
  if (isOracle.value && showTLSMtls.value) {
    const hasCert = Boolean(form.tlsCertPath.trim())
    const hasKey = Boolean(form.tlsKeyPath.trim())
    if (hasCert !== hasKey) {
      return t('core.connModal.errOracleMtlsPair')
    }
  }
  return ''
}

async function pickSQLiteFile() {
  pickingFile.value = 'sqlite'
  formError.value = ''
  try {
    const selected = await api.pickSQLiteFile()
    if (selected && selected.trim()) {
      form.filePath = selected.trim()
      if (!form.name.trim()) {
        form.name = fileBaseName(form.filePath)
      }
    }
  } catch (err) {
    formError.value = parseAppError(err).message
  } finally {
    pickingFile.value = ''
  }
}

async function pickLocalFile(kind: 'tls_ca' | 'tls_cert' | 'tls_key' | 'ssh_key') {
  pickingFile.value = kind
  formError.value = ''
  try {
    const selected = await api.pickLocalFile(kind)
    if (selected && selected.trim()) {
      const p = selected.trim()
      if (kind === 'tls_ca') form.tlsCaCertPath = p
      else if (kind === 'tls_cert') form.tlsCertPath = p
      else if (kind === 'tls_key') form.tlsKeyPath = p
      else if (kind === 'ssh_key') form.sshPrivateKeyPath = p
    }
  } catch (err) {
    formError.value = parseAppError(err).message
  } finally {
    pickingFile.value = ''
  }
}

function buildRequest(runtimeOverride?: { sshSecret?: string }): SaveConnectionRequest {
  if (form.driver === EngineType.EngineSQLite) {
    const fp = form.filePath.trim()
    return {
      id: form.id || undefined,
      name: form.name.trim() || fileBaseName(fp) || 'SQLite',
      driver: form.driver,
      envColor: form.envColor,
      readOnly: form.readOnly,
      params: {
        host: '',
        port: 0,
        username: '',
        defaultDatabase: '',
        filePath: fp,
        tls: { mode: 'disable' },
        connectTimeoutS: Number(form.connectTimeoutS) || 10,
      },
      password: '',
      updatePassword: false,
    }
  }

  // Strip hidden inapplicable TLS cert paths so backend ValidateTLSConfig never rejects stale hidden values.
  const tlsCa = showTLSCa.value ? form.tlsCaCertPath.trim() || undefined : undefined
  const tlsCert = showTLSMtls.value ? form.tlsCertPath.trim() || undefined : undefined
  const tlsKey = showTLSMtls.value ? form.tlsKeyPath.trim() || undefined : undefined

  const sshParam = form.sshEnabled
    ? {
        enabled: true,
        host: form.sshHost.trim(),
        port: Number(form.sshPort) || 22,
        username: form.sshUsername.trim(),
        authMethod: form.sshAuthMethod,
        privateKeyPath: form.sshAuthMethod === 'key' ? form.sshPrivateKeyPath.trim() : undefined,
        saveCredential: form.sshAuthMethod === 'agent' ? false : form.sshSaveCredential,
      }
    : undefined

  const effectiveSshPw =
    runtimeOverride?.sshSecret !== undefined && form.sshAuthMethod === 'password'
      ? runtimeOverride.sshSecret
      : form.sshPassword
  const effectiveSshPassphrase =
    runtimeOverride?.sshSecret !== undefined && form.sshAuthMethod === 'key'
      ? runtimeOverride.sshSecret
      : form.sshPassphrase

  const defaultPort = defaultPortForDriverAndTls(form.driver, form.tlsMode)

  return {
    id: form.id || undefined,
    name: form.name.trim() || `${engineLabel(form.driver)} ${form.host}:${form.port}`,
    driver: form.driver,
    envColor: form.envColor,
    readOnly: form.readOnly,
    params: {
      host: form.host.trim() || '127.0.0.1',
      port: Number(form.port) || defaultPort,
      username: form.username.trim(),
      defaultDatabase: form.defaultDatabase.trim(),
      filePath: '',
      tls: {
        mode: form.tlsMode,
        ...(tlsCa ? { caCertPath: tlsCa } : {}),
        ...(tlsCert ? { certPath: tlsCert } : {}),
        ...(tlsKey ? { keyPath: tlsKey } : {}),
      },
      ...(sshParam ? { ssh: sshParam } : {}),
      connectTimeoutS: Number(form.connectTimeoutS) || 10,
      errorCharset: form.driver === EngineType.EnginePostgres ? form.errorCharset.trim() || undefined : undefined,
    },
    password: form.password,
    updatePassword: form.id ? form.password.length > 0 || form.updatePassword : true,
    sshPassword: form.sshEnabled && form.sshAuthMethod === 'password' ? effectiveSshPw : undefined,
    updateSshPassword:
      form.sshEnabled && form.sshAuthMethod === 'password'
        ? form.id
          ? effectiveSshPw.length > 0 || form.updateSshPassword
          : true
        : false,
    sshPassphrase: form.sshEnabled && form.sshAuthMethod === 'key' ? effectiveSshPassphrase : undefined,
    updateSshPassphrase:
      form.sshEnabled && form.sshAuthMethod === 'key'
        ? form.id
          ? effectiveSshPassphrase.length > 0 || form.updateSshPassphrase
          : true
        : false,
  }
}

async function runTest() {
  const validationErr = validateTransportForm()
  if (validationErr) {
    formError.value = validationErr
    return
  }
  const seq = ++testSeq
  const startTargetKey = testTargetKey.value
  testing.value = true
  testResult.value = null
  formError.value = ''
  let runtimeSecret: string | undefined
  const isStale = () => !uiStore.connectionModalOpen || seq !== testSeq || testTargetKey.value !== startTargetKey
  try {
    for (let round = 0; round <= 4; round++) {
      const res = await api.testConnection(
        buildRequest(runtimeSecret !== undefined ? { sshSecret: runtimeSecret } : undefined),
      )
      if (isStale()) return
      testResult.value = res
      if (res.success || !res.error) {
        return
      }
      if (round < 4 && res.error.code === ErrorCode.ErrTunnelFailed && res.error.hostKeyChallenge) {
        const ch = res.error.hostKeyChallenge
        const confirmed = await uiStore.requestConfirm(buildHostKeyConfirmOptions(ch))
        if (!confirmed || isStale()) return
        await api.trustSSHHostKey(ch.hostPort, ch.algorithm, ch.fingerprint)
        if (isStale()) return
        continue
      }
      if (round < 4 && res.error.code === ErrorCode.ErrAuthFailed && res.error.sshAuthPrompt) {
        const sub = await uiStore.requestSSHSecret(res.error.sshAuthPrompt, { saveMode: 'form' })
        if (!sub || isStale()) return
        runtimeSecret = sub.secret
        if (sub.saveSecret) {
          form.sshSaveCredential = true
          if (form.sshAuthMethod === 'key') {
            form.sshPassphrase = sub.secret
            form.updateSshPassphrase = true
          } else {
            form.sshPassword = sub.secret
            form.updateSshPassword = true
          }
        }
        continue
      }
      return
    }
  } catch (err) {
    if (isStale()) return
    formError.value = parseAppError(err).message
  } finally {
    if (seq === testSeq) {
      testing.value = false
    }
  }
}

async function onSubmit() {
  if (saving.value) return
  const validationErr = validateTransportForm()
  if (validationErr) {
    formError.value = validationErr
    return
  }
  if (form.id) {
    if (wsStore.hasSubmittingTabs(form.id)) {
      formError.value = t('core.connModal.errSubmitting')
      return
    }
    if (wsStore.hasBrowseDraftsForConnection(form.id)) {
      const confirmed = await uiStore.requestConfirm({
        title: t('core.connModal.invalidateDraftsTitle'),
        message: t('core.connModal.invalidateDraftsMsg'),
        tone: 'warning',
        confirmLabel: t('core.connModal.invalidateDraftsConfirm'),
        cancelLabel: t('core.common.cancel'),
      })
      if (!confirmed) return
    }
  }
  saving.value = true
  formError.value = ''
  try {
    const saved = await connStore.saveConnection(buildRequest())
    uiStore.closeConnectionModal()
    if (!form.id) {
      void connStore.connect(saved.id)
    }
  } catch (err) {
    const e = parseAppError(err)
    formError.value = e.detail ? `${e.message} (${e.detail})` : e.message
  } finally {
    saving.value = false
  }
}

const envColors = ['default', 'green', 'amber', 'red'] as const
</script>

<template>
  <BaseModal
    :open="uiStore.connectionModalOpen"
    :title="form.id ? t('core.connModal.editTitle') : t('core.connModal.newTitle')"
    max-width-class="max-w-xl"
    max-height-class="max-h-[92vh]"
    test-id="connection-modal"
    @close="uiStore.closeConnectionModal()"
  >
    <form class="p-5 space-y-4 overflow-y-auto" @submit.prevent="onSubmit">
      <div class="grid grid-cols-3 gap-2 sm:grid-cols-5">
        <button
          v-for="opt in driverOptions"
          :key="opt.value"
          type="button"
          class="h-10 px-3 rounded-lg border font-medium text-xs cursor-pointer outline-none transition-colors"
          :class="
            form.driver === opt.value
              ? 'border-accent bg-accent-soft text-accent-text'
              : 'border-border bg-canvas text-ink hover:bg-subtle'
          "
          @click="onDriverChange(opt.value)"
        >
          {{ opt.label }}
        </button>
      </div>

      <!-- Name -->
      <label class="flex flex-col gap-1.5 text-xs">
        <span class="text-ink-secondary">{{ t('core.connModal.nameLabel') }}</span>
        <input
          v-model="form.name"
          type="text"
          class="input-field"
          :placeholder="isSQLite ? t('core.connModal.namePlaceholderSqlite') : t('core.connModal.namePlaceholderNet')"
        />
      </label>

      <!-- Environment Color -->
      <div class="flex flex-col gap-1.5 text-xs">
        <span class="text-ink-secondary">{{ t('core.connModal.envColorLabel') }}</span>
        <div class="grid grid-cols-4 gap-2">
          <button
            v-for="c in envColors"
            :key="c"
            type="button"
            class="h-9 px-3 rounded-lg border text-xs font-medium text-ink flex items-center justify-center gap-2 cursor-pointer outline-none transition-colors"
            :class="form.envColor === c ? 'bg-subtle' : 'bg-canvas border-border hover:bg-subtle'"
            :style="form.envColor === c ? { borderColor: envColorHex(c) } : undefined"
            @click="form.envColor = c"
          >
            <span class="w-2.5 h-2.5 rounded-full shrink-0" :style="{ background: envColorHex(c) }" />
            <span>{{ localizedEnvColorLabel(c) }}</span>
          </button>
        </div>
        <div v-if="form.envColor === 'red'" class="text-[11px] text-danger">
          {{ t('core.connModal.prodWarning') }}
        </div>
      </div>

      <!-- SQLite Local File Mode -->
      <template v-if="isSQLite">
        <div class="flex flex-col gap-1.5 text-xs">
          <span class="text-ink-secondary">{{ t('core.connModal.sqlitePathLabel') }}</span>
          <div class="flex items-center gap-2">
            <input
              v-model="form.filePath"
              type="text"
              class="input-field font-mono-tabular flex-1"
              :placeholder="t('core.connModal.sqlitePathPlaceholder')"
              required
            />
            <button
              type="button"
              class="btn h-[36px] shrink-0"
              :disabled="pickingFile === 'sqlite'"
              @click="pickSQLiteFile"
            >
              <Loader2 v-if="pickingFile === 'sqlite'" class="w-3.5 h-3.5 animate-spin" />
              <FolderOpen v-else class="w-3.5 h-3.5" />
              {{ t('core.connModal.pickFileBtn') }}
            </button>
          </div>
          <div class="text-[11px] text-ink-muted">
            {{ t('core.connModal.sqlitePathHint') }}
          </div>
        </div>
      </template>

      <!-- Network connections -->
      <template v-else>
        <div class="grid grid-cols-12 gap-3">
          <label class="col-span-8 flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">{{ t('core.connModal.hostLabel') }}</span>
            <input v-model="form.host" type="text" class="input-field font-mono-tabular" required />
          </label>
          <label class="col-span-4 flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">{{ t('core.connModal.portLabel') }}</span>
            <input
              v-model.number="form.port"
              type="number"
              data-testid="connection-port-input"
              class="input-field font-mono-tabular"
              required
              @input="portFollowsDefault = false"
            />
          </label>
        </div>

        <div class="grid grid-cols-2 gap-3">
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">{{ t('core.connModal.usernameLabel') }}</span>
            <input v-model="form.username" type="text" class="input-field font-mono-tabular" required />
          </label>
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">
              {{ t('core.connModal.passwordLabel') }}
              <span v-if="form.id" class="text-[11px] text-ink-faint">{{ t('core.connModal.passwordKeepHint') }}</span>
            </span>
            <input
              v-model="form.password"
              type="password"
              class="input-field font-mono-tabular"
              :placeholder="form.id ? t('core.connModal.passwordUnchangedPlaceholder') : t('core.connModal.passwordInputPlaceholder')"
            />
          </label>
        </div>

        <div class="grid grid-cols-2 gap-3">
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">{{ isOracle ? t('core.connModal.serviceNameLabel') : t('core.connModal.defaultDbLabel') }}</span>
            <input
              v-model="form.defaultDatabase"
              type="text"
              class="input-field font-mono-tabular"
              :required="isOracle"
              :placeholder="isOracle ? t('core.connModal.serviceNamePlaceholder') : form.driver === EngineType.EnginePostgres ? 'postgres' : t('core.connModal.defaultDbPlaceholder')"
            />
          </label>
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">{{ t('core.connModal.tlsModeLabel') }}</span>
            <select v-model="form.tlsMode" data-testid="tls-mode-select" class="input-field">
              <option value="disable">{{ isOracle ? t('core.connModal.tlsDisableOracle') : t('core.connModal.tlsDisable') }}</option>
              <option value="prefer" :disabled="isOracle">
                {{ isOracle ? t('core.connModal.tlsPreferOracle') : t('core.connModal.tlsPrefer') }}
              </option>
              <option value="require" :disabled="isOracle">
                {{ isOracle ? t('core.connModal.tlsRequireOracle') : t('core.connModal.tlsRequire') }}
              </option>
              <option value="verify-ca" :disabled="isOracle">
                {{ isOracle ? t('core.connModal.tlsVerifyCaOracle') : t('core.connModal.tlsVerifyCa') }}
              </option>
              <option value="verify-full">
                {{ isOracle ? t('core.connModal.tlsVerifyFullOracle') : t('core.connModal.tlsVerifyFull') }}
              </option>
            </select>
          </label>
        </div>

        <div
          v-if="isOracle"
          data-testid="oracle-tls-helper"
          class="rounded-md border px-3 py-2 text-[11px] leading-relaxed"
          :class="
            isOracleUnsupportedTls
              ? 'border-danger bg-danger-soft text-danger'
              : 'border-border bg-surface text-ink-muted'
          "
        >
          <template v-if="isOracleUnsupportedTls">
            {{ t('core.connModal.oracleTlsUnsupported', { mode: form.tlsMode }) }}
          </template>
          <template v-else>
            {{ t('core.connModal.oracleTlsHelper') }}
          </template>
        </div>

        <!-- TLS Certificate Paths (CA / mTLS) -->
        <div
          v-if="showTLSCa || showTLSMtls"
          data-testid="tls-cert-section"
          class="rounded-lg border border-border bg-surface p-3 space-y-2.5 text-xs"
        >
          <div class="font-medium text-ink flex items-center gap-1.5">
            <Lock class="w-3.5 h-3.5 text-accent" />
            <span>{{
              isOracle
                ? t('core.connModal.tlsSectionOracle')
                : showTLSCa
                  ? t('core.connModal.tlsSectionCaMtls')
                  : t('core.connModal.tlsSectionMtlsOnly')
            }}</span>
          </div>

          <div v-if="isOracle && form.sshEnabled" data-testid="oracle-ssh-tcps-note" class="text-[11px] text-ink-muted">
            {{ t('core.connModal.oracleSshTcpsNote', { host: form.host.trim() || 'Host' }) }}
          </div>

          <div v-if="showTLSCa" class="flex flex-col gap-1">
            <span class="text-ink-secondary">{{ t('core.connModal.tlsCaLabel') }}</span>
            <div class="flex items-center gap-2">
              <input
                v-model="form.tlsCaCertPath"
                type="text"
                data-testid="tls-ca-input"
                class="input-field font-mono-tabular flex-1"
                placeholder="/path/to/ca.pem"
              />
              <button
                type="button"
                class="btn h-[36px] shrink-0"
                :disabled="pickingFile === 'tls_ca'"
                @click="pickLocalFile('tls_ca')"
              >
                <FolderOpen class="w-3.5 h-3.5" />
                {{ t('core.common.browse') }}
              </button>
            </div>
          </div>

          <div v-if="showTLSMtls" class="grid grid-cols-1 gap-2">
            <div class="flex flex-col gap-1">
              <span class="text-ink-secondary">{{ t('core.connModal.tlsCertLabel') }}</span>
              <div class="flex items-center gap-2">
                <input
                  v-model="form.tlsCertPath"
                  type="text"
                  data-testid="tls-cert-input"
                  class="input-field font-mono-tabular flex-1"
                  placeholder="/path/to/client-cert.pem"
                />
                <button
                  type="button"
                  class="btn h-[36px] shrink-0"
                  :disabled="pickingFile === 'tls_cert'"
                  @click="pickLocalFile('tls_cert')"
                >
                  <FolderOpen class="w-3.5 h-3.5" />
                  {{ t('core.common.browse') }}
                </button>
              </div>
            </div>
            <div class="flex flex-col gap-1">
              <span class="text-ink-secondary">{{ t('core.connModal.tlsKeyLabel') }}</span>
              <div class="flex items-center gap-2">
                <input
                  v-model="form.tlsKeyPath"
                  type="text"
                  data-testid="tls-key-input"
                  class="input-field font-mono-tabular flex-1"
                  placeholder="/path/to/client-key.pem"
                />
                <button
                  type="button"
                  class="btn h-[36px] shrink-0"
                  :disabled="pickingFile === 'tls_key'"
                  @click="pickLocalFile('tls_key')"
                >
                  <FolderOpen class="w-3.5 h-3.5" />
                  {{ t('core.common.browse') }}
                </button>
              </div>
            </div>
          </div>
        </div>

        <!-- SSH Bastion Tunnel Section -->
        <div data-testid="ssh-tunnel-section" class="rounded-lg border border-border bg-surface overflow-hidden text-xs">
          <label class="px-3 py-2.5 flex items-center justify-between gap-2 cursor-pointer select-none">
            <span class="flex items-center gap-1.5 font-medium text-ink">
              <KeyRound class="w-3.5 h-3.5 text-accent" />
              <span>{{ t('core.connModal.sshTunnelTitle') }}</span>
            </span>
            <span class="flex items-center gap-1.5">
              <input
                v-model="form.sshEnabled"
                type="checkbox"
                data-testid="ssh-enabled-checkbox"
                class="accent-accent"
              />
              <span class="text-ink-secondary">{{ t('core.common.enable') }}</span>
            </span>
          </label>

          <div v-if="form.sshEnabled" class="px-3 pb-3 pt-1 border-t border-border space-y-3">
            <div class="grid grid-cols-12 gap-2.5">
              <label class="col-span-8 flex flex-col gap-1">
                <span class="text-ink-secondary">{{ t('core.connModal.sshHostLabel') }}</span>
                <input
                  v-model="form.sshHost"
                  type="text"
                  data-testid="ssh-host-input"
                  class="input-field font-mono-tabular"
                  placeholder="bastion.example.com"
                  required
                />
              </label>
              <label class="col-span-4 flex flex-col gap-1">
                <span class="text-ink-secondary">{{ t('core.connModal.sshPortLabel') }}</span>
                <input
                  v-model.number="form.sshPort"
                  type="number"
                  data-testid="ssh-port-input"
                  class="input-field font-mono-tabular"
                  min="1"
                  max="65535"
                  required
                />
              </label>
            </div>

            <div class="grid grid-cols-12 gap-2.5">
              <label class="col-span-5 flex flex-col gap-1">
                <span class="text-ink-secondary">{{ t('core.connModal.sshUsernameLabel') }}</span>
                <input
                  v-model="form.sshUsername"
                  type="text"
                  data-testid="ssh-username-input"
                  class="input-field font-mono-tabular"
                  placeholder="ubuntu"
                  required
                />
              </label>
              <div class="col-span-7 flex flex-col gap-1">
                <span class="text-ink-secondary">{{ t('core.connModal.sshAuthLabel') }}</span>
                <div class="grid grid-cols-3 gap-1.5">
                  <button
                    v-for="opt in sshAuthOptions"
                    :key="opt.value"
                    type="button"
                    :data-testid="`ssh-auth-${opt.value}`"
                    class="h-[36px] px-2 rounded-lg border text-xs font-medium cursor-pointer transition-colors"
                    :class="
                      form.sshAuthMethod === opt.value
                        ? 'border-accent bg-accent-soft text-accent-text'
                        : 'border-border bg-canvas text-ink hover:bg-subtle'
                    "
                    @click="form.sshAuthMethod = opt.value"
                  >
                    {{ opt.label }}
                  </button>
                </div>
              </div>
            </div>

            <!-- Password Auth -->
            <template v-if="form.sshAuthMethod === 'password'">
              <label class="flex items-center gap-2 cursor-pointer select-none">
                <input
                  v-model="form.sshSaveCredential"
                  type="checkbox"
                  data-testid="ssh-save-credential-checkbox"
                  class="accent-accent"
                />
                <span class="text-ink font-medium">{{ t('core.connModal.sshRememberPassword') }}</span>
              </label>

              <label class="flex flex-col gap-1">
                <span class="text-ink-secondary">
                  {{ t('core.connModal.sshPasswordLabel') }}
                  <span v-if="!form.sshSaveCredential" class="text-[11px] text-ink-faint">
                    {{ t('core.connModal.sshPasswordUnsavedHint') }}
                  </span>
                  <span v-else-if="form.id && form.hasSavedSshPassword" class="text-[11px] text-ink-faint">
                    {{ t('core.connModal.sshPasswordKeepHint') }}
                  </span>
                </span>
                <input
                  v-model="form.sshPassword"
                  type="password"
                  data-testid="ssh-password-input"
                  class="input-field font-mono-tabular"
                  :placeholder="
                    form.sshSaveCredential && form.id && form.hasSavedSshPassword
                      ? t('core.connModal.passwordUnchangedPlaceholder')
                      : form.sshSaveCredential
                        ? t('core.connModal.sshPasswordPlaceholder')
                        : t('core.connModal.sshPasswordTempPlaceholder')
                  "
                />
              </label>
            </template>

            <!-- Private Key Auth -->
            <template v-else-if="form.sshAuthMethod === 'key'">
              <div class="flex flex-col gap-1">
                <span class="text-ink-secondary">{{ t('core.connModal.sshKeyPathLabel') }}</span>
                <div class="flex items-center gap-2">
                  <input
                    v-model="form.sshPrivateKeyPath"
                    type="text"
                    data-testid="ssh-key-path-input"
                    class="input-field font-mono-tabular flex-1"
                    placeholder="~/.ssh/id_ed25519"
                    required
                  />
                  <button
                    type="button"
                    class="btn h-[36px] shrink-0"
                    :disabled="pickingFile === 'ssh_key'"
                    @click="pickLocalFile('ssh_key')"
                  >
                    <FolderOpen class="w-3.5 h-3.5" />
                    {{ t('core.common.browse') }}
                  </button>
                </div>
              </div>

              <label class="flex items-center gap-2 cursor-pointer select-none">
                <input
                  v-model="form.sshSaveCredential"
                  type="checkbox"
                  data-testid="ssh-save-credential-checkbox"
                  class="accent-accent"
                />
                <span class="text-ink font-medium">{{ t('core.connModal.sshRememberPassphrase') }}</span>
              </label>

              <label class="flex flex-col gap-1">
                <span class="text-ink-secondary">
                  {{ t('core.connModal.sshPassphraseLabel') }}
                  <span v-if="!form.sshSaveCredential" class="text-[11px] text-ink-faint">
                    {{ t('core.connModal.sshPassphraseUnsavedHint') }}
                  </span>
                  <span v-else-if="form.id && form.hasSavedSshPassphrase" class="text-[11px] text-ink-faint">
                    {{ t('core.connModal.sshPassphraseKeepHint') }}
                  </span>
                </span>
                <input
                  v-model="form.sshPassphrase"
                  type="password"
                  data-testid="ssh-passphrase-input"
                  class="input-field font-mono-tabular"
                  :placeholder="
                    form.sshSaveCredential && form.id && form.hasSavedSshPassphrase
                      ? t('core.connModal.passwordUnchangedPlaceholder')
                      : t('core.connModal.sshPassphrasePlaceholder')
                  "
                />
              </label>
            </template>

            <!-- SSH Agent Auth -->
            <div v-else class="rounded-md border border-border bg-canvas px-3 py-2 text-[11px] text-ink-muted leading-relaxed">
              {{ t('core.connModal.sshAgentHintBefore') }}<code class="font-mono-tabular">SSH_AUTH_SOCK</code>{{ t('core.connModal.sshAgentHintAfter') }}
            </div>
          </div>
        </div>

        <label v-if="form.driver === EngineType.EnginePostgres" class="flex flex-col gap-1.5 text-xs">
          <span class="text-ink-secondary">{{ t('core.connModal.errorCharsetLabel') }}</span>
          <input v-model="form.errorCharset" type="text" class="input-field font-mono-tabular" :placeholder="t('core.connModal.errorCharsetPlaceholder')" />
        </label>
      </template>

      <!-- Read-Only Protection Toggle -->
      <label class="flex items-start gap-2.5 rounded-lg border border-border bg-surface p-3 cursor-pointer">
        <input
          v-model="form.readOnly"
          data-testid="connection-readonly-checkbox"
          type="checkbox"
          class="mt-0.5 accent-accent"
        />
        <div class="space-y-0.5 text-xs">
          <div class="font-medium text-ink flex items-center gap-1.5">
            <Shield class="w-3.5 h-3.5 text-warning" />
            <template v-if="isOracle">
              {{ form.readOnly ? t('core.connModal.readOnlyOracleOn') : t('core.connModal.readOnlyOracleOff') }}
            </template>
            <template v-else-if="isSQLite">
              {{ t('core.connModal.readOnlySqlite') }}
            </template>
            <template v-else>
              {{ t('core.connModal.readOnlyDefault') }}
            </template>
          </div>
          <div data-testid="oracle-readonly-helper" class="text-[11px] leading-relaxed text-ink-muted">
            <template v-if="isOracle">
              <template v-if="form.readOnly">
                {{ t('core.connModal.readOnlyOracleOnHelper') }}
              </template>
              <template v-else>
                {{ t('core.connModal.readOnlyOracleOffHelper') }}
              </template>
            </template>
            <template v-else-if="isSQLite">
              {{ t('core.connModal.readOnlySqliteHelper') }}
            </template>
            <template v-else>
              {{ t('core.connModal.readOnlyDefaultHelper') }}
            </template>
          </div>
        </div>
      </label>

      <!-- Test Result Feedback -->
      <div
        v-if="testResult"
        class="rounded-lg border px-3 py-2 text-xs flex items-start gap-2"
        :class="
          testResult.success
            ? 'bg-success-soft border-success text-success'
            : 'bg-danger-soft border-danger text-danger'
        "
      >
        <CheckCircle2 v-if="testResult.success" class="w-4 h-4 shrink-0 mt-0.5" />
        <XCircle v-else class="w-4 h-4 shrink-0 mt-0.5" />
        <div class="min-w-0">
          <template v-if="testResult.success">
            <div class="font-medium">
              {{
                t('core.connModal.testSuccess', {
                  engine: engineLabel(testResult.detectedType),
                  version: testResult.serverVersion,
                  latency: testResult.latencyMs,
                })
              }}
            </div>
            <div
              v-if="testResult.serverPdb || testResult.serverService || testResult.currentSchema || testResult.transportMode"
              data-testid="test-connection-identity"
              class="font-mono-tabular text-[11px] opacity-90 mt-0.5 break-all"
            >
              {{
                [
                  testResult.serverPdb ? `PDB: ${testResult.serverPdb}` : '',
                  testResult.serverService ? `Service: ${testResult.serverService}` : '',
                  testResult.currentSchema ? `Owner: ${testResult.currentSchema}` : '',
                  testResult.transportMode ? t('core.connModal.transportPrefix', { mode: testResult.transportMode }) : '',
                ]
                  .filter(Boolean)
                  .join(' · ')
              }}
            </div>
          </template>
          <template v-if="!testResult.success">
            <div class="font-medium">{{ testResult.error?.message || t('core.connModal.testFailedDefault') }}</div>
            <div v-if="testResult.error?.detail" class="font-mono-tabular text-[11px] opacity-85 break-all mt-0.5">
              {{ testResult.error.detail }}
            </div>
          </template>
        </div>
      </div>

      <AlertBanner v-if="formError" tone="danger" compact hide-icon>
        {{ formError }}
      </AlertBanner>

      <!-- Footer Buttons -->
      <div class="pt-2 flex items-center justify-between gap-2">
        <button type="button" data-testid="test-connection-btn" class="btn" :disabled="testing" @click="runTest">
          <Loader2 v-if="testing" class="w-3.5 h-3.5 animate-spin" />
          {{ t('core.connModal.testBtn') }}
        </button>

        <div class="flex items-center gap-2">
          <button type="button" class="btn" @click="uiStore.closeConnectionModal()">{{ t('core.common.cancel') }}</button>
          <button type="submit" data-testid="save-connection-btn" class="btn btn-primary" :disabled="saving">
            <Loader2 v-if="saving" class="w-3.5 h-3.5 animate-spin" />
            {{ form.id ? t('core.connModal.saveEditBtn') : t('core.connModal.saveConnectBtn') }}
          </button>
        </div>
      </div>
    </form>
  </BaseModal>
</template>
