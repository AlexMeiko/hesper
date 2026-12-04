<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { CheckCircle2, FolderOpen, KeyRound, Loader2, Lock, Shield, XCircle } from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import { EngineType, ErrorCode, type SaveConnectionRequest, type TestConnectionResult } from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { engineLabel, envColorHex, envColorLabel, fileBaseName } from '@/utils/format'
import { buildHostKeyConfirmOptions } from '@/utils/sshChallenge'
import { defaultPortForEngine } from '@/utils/tableMeta'
import BaseModal from './BaseModal.vue'

const connStore = useConnectionsStore()
const uiStore = useUiStore()
const wsStore = useWorkspaceStore()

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

const sshAuthOptions: { value: 'password' | 'key' | 'agent'; label: string }[] = [
  { value: 'password', label: '密码' },
  { value: 'key', label: '私钥文件' },
  { value: 'agent', label: 'SSH Agent' },
]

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
    return 'Oracle 仅支持 disable (TCP) 与 verify-full (TCPS / mTLS) 模式，请先切换 TLS 加密模式'
  }
  if (isOracle.value && showTLSMtls.value) {
    const hasCert = Boolean(form.tlsCertPath.trim())
    const hasKey = Boolean(form.tlsKeyPath.trim())
    if (hasCert !== hasKey) {
      return '启用 Oracle mTLS 双向认证时，客户端证书路径与客户端私钥路径必须成对填写'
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
      formError.value = '该连接有表格变更正在提交中，请等待提交结果返回后再修改连接配置'
      return
    }
    if (wsStore.hasBrowseDraftsForConnection(form.id)) {
      const confirmed = await uiStore.requestConfirm({
        title: '保存连接配置并使旧草稿失效',
        message:
          '该连接下存在未提交或待核对的表格草稿。保存连接配置后，原有表浏览页与旧预览将立即失效，需重新读取表数据后再继续写入，确认保存吗？',
        tone: 'warning',
        confirmLabel: '保存连接配置',
        cancelLabel: '取消',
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
    :title="form.id ? '编辑数据库连接' : '新建数据库连接'"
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
        <span class="text-ink-secondary">连接名称</span>
        <input
          v-model="form.name"
          type="text"
          class="input-field"
          :placeholder="isSQLite ? '例如：本地业务库 (app.db)' : '例如：生产订单库 (只读)'"
        />
      </label>

      <!-- Environment Color -->
      <div class="flex flex-col gap-1.5 text-xs">
        <span class="text-ink-secondary">环境色标识</span>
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
            <span>{{ envColorLabel(c) }}</span>
          </button>
        </div>
        <div v-if="form.envColor === 'red'" class="text-[11px] text-danger">
          生产环境连接在执行 DROP、TRUNCATE 或无 WHERE 的 UPDATE / DELETE 前将弹出二次确认。
        </div>
      </div>

      <!-- SQLite Local File Mode -->
      <template v-if="isSQLite">
        <div class="flex flex-col gap-1.5 text-xs">
          <span class="text-ink-secondary">SQLite 数据库文件路径</span>
          <div class="flex items-center gap-2">
            <input
              v-model="form.filePath"
              type="text"
              class="input-field font-mono-tabular flex-1"
              placeholder="例如 /path/to/database.db (支持 .db / .sqlite / .sqlite3)"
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
              选择文件...
            </button>
          </div>
          <div class="text-[11px] text-ink-muted">
            直接读取已存在的本地 SQLite 文件；若路径不存在将直接报错，不会静默创建空库文件。
          </div>
        </div>
      </template>

      <!-- Network connections -->
      <template v-else>
        <div class="grid grid-cols-12 gap-3">
          <label class="col-span-8 flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">主机地址 (Host)</span>
            <input v-model="form.host" type="text" class="input-field font-mono-tabular" required />
          </label>
          <label class="col-span-4 flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">端口 (Port)</span>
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
            <span class="text-ink-secondary">用户名</span>
            <input v-model="form.username" type="text" class="input-field font-mono-tabular" required />
          </label>
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">
              密码
              <span v-if="form.id" class="text-[11px] text-ink-faint">(留空则保持原密码)</span>
            </span>
            <input
              v-model="form.password"
              type="password"
              class="input-field font-mono-tabular"
              :placeholder="form.id ? '•••••••• (未修改)' : '输入密码'"
            />
          </label>
        </div>

        <div class="grid grid-cols-2 gap-3">
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">{{ isOracle ? 'Service name' : '默认数据库 (可选)' }}</span>
            <input
              v-model="form.defaultDatabase"
              type="text"
              class="input-field font-mono-tabular"
              :required="isOracle"
              :placeholder="isOracle ? '例如 FREEPDB1' : form.driver === EngineType.EnginePostgres ? 'postgres' : '例如 app_db'"
            />
          </label>
          <label class="flex flex-col gap-1 text-xs">
            <span class="text-ink-secondary">TLS 加密模式</span>
            <select v-model="form.tlsMode" data-testid="tls-mode-select" class="input-field">
              <option value="disable">{{ isOracle ? '关闭 - TCP (disable)' : '关闭 (disable)' }}</option>
              <option value="prefer" :disabled="isOracle">
                {{ isOracle ? '优先 (prefer - Oracle 不支持)' : '优先 (prefer)' }}
              </option>
              <option value="require" :disabled="isOracle">
                {{ isOracle ? '强制加密 (require - Oracle 不支持)' : '强制加密 (require)' }}
              </option>
              <option value="verify-ca" :disabled="isOracle">
                {{ isOracle ? '校验 CA 证书链 (verify-ca - Oracle 不支持)' : '校验 CA 证书链 (verify-ca)' }}
              </option>
              <option value="verify-full">
                {{ isOracle ? 'TCPS 严格校验 CA 与主机名 / mTLS (verify-full)' : '严格校验 CA 与主机名 (verify-full)' }}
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
            当前配置的 TLS 模式 ({{ form.tlsMode }}) 不受 Oracle 支持，请切换为关闭 (disable / TCP) 或严格校验 (verify-full / TCPS)。
          </template>
          <template v-else>
            Oracle 仅开放关闭 (TCP / disable) 与 TCPS 严格校验 (verify-full，支持自定义 CA 与可选客户端证书 mTLS)，不支持 prefer / require / verify-ca。启用 verify-full 时严格校验服务端证书链与上方 Oracle 主机名 (即使经 SSH 隧道转发也校验数据库主机名)，校验失败绝不降级为 TCP。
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
                ? 'Oracle TCPS 证书配置 (verify-full CA 校验 / 可选双向 mTLS)'
                : `TLS 证书配置 (${showTLSCa ? 'CA 校验 / 可选双向 mTLS' : '可选双向 mTLS 客户端证书'})`
            }}</span>
          </div>

          <div v-if="isOracle && form.sshEnabled" data-testid="oracle-ssh-tcps-note" class="text-[11px] text-ink-muted">
            SSH 隧道 + TCPS 模式下，TLS 证书主机名仍严格校验上方 Oracle 主机地址 ({{ form.host.trim() || 'Host' }})，不会使用 SSH 跳板机地址。
          </div>

          <div v-if="showTLSCa" class="flex flex-col gap-1">
            <span class="text-ink-secondary">CA 根证书路径 (留空则使用系统根证书)</span>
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
                浏览
              </button>
            </div>
          </div>

          <div v-if="showTLSMtls" class="grid grid-cols-1 gap-2">
            <div class="flex flex-col gap-1">
              <span class="text-ink-secondary">客户端证书路径 (mTLS，可选)</span>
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
                  浏览
                </button>
              </div>
            </div>
            <div class="flex flex-col gap-1">
              <span class="text-ink-secondary">客户端私钥路径 (mTLS，与客户端证书成对填写)</span>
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
                  浏览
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
              <span>SSH 隧道</span>
            </span>
            <span class="flex items-center gap-1.5">
              <input
                v-model="form.sshEnabled"
                type="checkbox"
                data-testid="ssh-enabled-checkbox"
                class="accent-accent"
              />
              <span class="text-ink-secondary">启用</span>
            </span>
          </label>

          <div v-if="form.sshEnabled" class="px-3 pb-3 pt-1 border-t border-border space-y-3">
            <div class="grid grid-cols-12 gap-2.5">
              <label class="col-span-8 flex flex-col gap-1">
                <span class="text-ink-secondary">SSH 主机</span>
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
                <span class="text-ink-secondary">SSH 端口</span>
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
                <span class="text-ink-secondary">SSH 用户名</span>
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
                <span class="text-ink-secondary">认证方式</span>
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
                <span class="text-ink font-medium">记住 SSH 密码 (保存到系统钥匙串 / 加密库)</span>
              </label>

              <label class="flex flex-col gap-1">
                <span class="text-ink-secondary">
                  SSH 密码
                  <span v-if="!form.sshSaveCredential" class="text-[11px] text-ink-faint">
                    (未勾选记住，保存时不落盘；仅用于当前测试，每次新建连接弹窗输入)
                  </span>
                  <span v-else-if="form.id && form.hasSavedSshPassword" class="text-[11px] text-ink-faint">
                    (留空则保持已保存密码)
                  </span>
                </span>
                <input
                  v-model="form.sshPassword"
                  type="password"
                  data-testid="ssh-password-input"
                  class="input-field font-mono-tabular"
                  :placeholder="
                    form.sshSaveCredential && form.id && form.hasSavedSshPassword
                      ? '•••••••• (未修改)'
                      : form.sshSaveCredential
                        ? '输入 SSH 登录密码'
                        : '测试连接可临时填写，保存时不存储'
                  "
                />
              </label>
            </template>

            <!-- Private Key Auth -->
            <template v-else-if="form.sshAuthMethod === 'key'">
              <div class="flex flex-col gap-1">
                <span class="text-ink-secondary">SSH 私钥文件路径</span>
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
                    浏览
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
                <span class="text-ink font-medium">记住私钥口令 (未加密私钥可留空)</span>
              </label>

              <label class="flex flex-col gap-1">
                <span class="text-ink-secondary">
                  私钥口令 (Passphrase，可选)
                  <span v-if="!form.sshSaveCredential" class="text-[11px] text-ink-faint">
                    (未勾选记住，保存时不落盘，需要时弹窗输入)
                  </span>
                  <span v-else-if="form.id && form.hasSavedSshPassphrase" class="text-[11px] text-ink-faint">
                    (留空则保持已保存口令)
                  </span>
                </span>
                <input
                  v-model="form.sshPassphrase"
                  type="password"
                  data-testid="ssh-passphrase-input"
                  class="input-field font-mono-tabular"
                  :placeholder="
                    form.sshSaveCredential && form.id && form.hasSavedSshPassphrase
                      ? '•••••••• (未修改)'
                      : '若私钥无口令可留空'
                  "
                />
              </label>
            </template>

            <!-- SSH Agent Auth -->
            <div v-else class="rounded-md border border-border bg-canvas px-3 py-2 text-[11px] text-ink-muted leading-relaxed">
              将自动连接本机 SSH Agent (Linux / macOS 使用 <code class="font-mono-tabular">SSH_AUTH_SOCK</code>，Windows 使用 OpenSSH Authentication Agent 命名管道)。
            </div>
          </div>
        </div>

        <label v-if="form.driver === EngineType.EnginePostgres" class="flex flex-col gap-1.5 text-xs">
          <span class="text-ink-secondary">连接报错编码 (可选)</span>
          <input v-model="form.errorCharset" type="text" class="input-field font-mono-tabular" placeholder="例如 GBK 或 Windows-1252" />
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
              {{ form.readOnly ? '只读模式 (默认勾选，拦截网格写入与对象清理)' : '已开启 Oracle 可写模式 (网格写入与对象清理可用)' }}
            </template>
            <template v-else-if="isSQLite">
              以只读模式打开文件 (引擎级 mode=ro + query_only=ON)
            </template>
            <template v-else>
              启用客户端只读保护 (防误写提示与只读会话)
            </template>
          </div>
          <div data-testid="oracle-readonly-helper" class="text-[11px] leading-relaxed text-ink-muted">
            <template v-if="isOracle">
              <template v-if="form.readOnly">
                默认以只读模式保护：全部表网格写入 (新增/修改/删除) 与对象清理 (TRUNCATE/DROP) 均在前后端拦截。取消勾选后可启用参数化事务网格编辑与对象清理 (受数据库账号权限约束)；SQL 查询工作台始终保持受限只读查询。
              </template>
              <template v-else>
                已开放参数化事务网格编辑 (INSERT/UPDATE/DELETE) 与对象清理 (TRUNCATE/DROP)，实际权限始终由数据库账号决定；SQL 查询工作台仍保持受限只读查询 (不支持自由 DML/DDL/PLSQL)。
              </template>
            </template>
            <template v-else-if="isSQLite">
              SQLite 引擎将以只读权限打开文件并启用 query_only，从底层拦截所有写入与 DDL 操作。
            </template>
            <template v-else>
              客户端会自动拦截显式写语句并设置会话只读；生产环境的强只读约束请始终以数据库账号实际权限为准。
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
              连接成功 · {{ engineLabel(testResult.detectedType) }} {{ testResult.serverVersion }} ({{ testResult.latencyMs }} ms)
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
                  testResult.transportMode ? `传输: ${testResult.transportMode}` : '',
                ]
                  .filter(Boolean)
                  .join(' · ')
              }}
            </div>
          </template>
          <template v-if="!testResult.success">
            <div class="font-medium">{{ testResult.error?.message || '连接测试失败' }}</div>
            <div v-if="testResult.error?.detail" class="font-mono-tabular text-[11px] opacity-85 break-all mt-0.5">
              {{ testResult.error.detail }}
            </div>
          </template>
        </div>
      </div>

      <div v-if="formError" class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2 text-xs">
        {{ formError }}
      </div>

      <!-- Footer Buttons -->
      <div class="pt-2 flex items-center justify-between gap-2">
        <button type="button" data-testid="test-connection-btn" class="btn" :disabled="testing" @click="runTest">
          <Loader2 v-if="testing" class="w-3.5 h-3.5 animate-spin" />
          测试连接
        </button>

        <div class="flex items-center gap-2">
          <button type="button" class="btn" @click="uiStore.closeConnectionModal()">取消</button>
          <button type="submit" data-testid="save-connection-btn" class="btn btn-primary" :disabled="saving">
            <Loader2 v-if="saving" class="w-3.5 h-3.5 animate-spin" />
            {{ form.id ? '保存修改' : '保存并连接' }}
          </button>
        </div>
      </div>
    </form>
  </BaseModal>
</template>
