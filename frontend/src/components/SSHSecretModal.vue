<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { KeyRound } from 'lucide-vue-next'
import { useI18n } from '@/i18n'
import { useUiStore } from '@/stores/ui'
import BaseModal from './BaseModal.vue'

const uiStore = useUiStore()
const { t } = useI18n()
const prompt = computed(() => uiStore.sshSecretPrompt)

const secretInput = ref('')
const saveSecret = ref(false)

watch(prompt, (next) => {
  if (!next) return
  secretInput.value = ''
  saveSecret.value = false // Always default unchecked so users never overwrite stored credentials unintentionally
})

const isAgent = computed(() => prompt.value?.authMethod === 'agent')
const isPassphrase = computed(() => !isAgent.value && (prompt.value?.authMethod === 'key' || Boolean(prompt.value?.needPassphrase)))
const isFormSaveMode = computed(() => uiStore.sshSecretSaveMode === 'form')

function submit() {
  if (isAgent.value) {
    uiStore.resolveSSHSecret({
      secret: '',
      saveSecret: false,
    })
    return
  }
  if (!secretInput.value) return
  uiStore.resolveSSHSecret({
    secret: secretInput.value,
    saveSecret: saveSecret.value,
  })
}

function cancel() {
  uiStore.resolveSSHSecret(null)
}
</script>

<template>
  <BaseModal
    :open="Boolean(prompt)"
    max-width-class="max-w-md"
    max-height-class="max-h-[82vh]"
    z-index-class="z-60"
    test-id="ssh-secret-modal"
    @close="cancel"
  >
    <template #header>
      <div class="flex items-center gap-2">
        <KeyRound class="w-4 h-4 shrink-0 text-accent" />
        <span class="font-semibold text-sm text-ink truncate">
          {{
            isAgent
              ? t('core.sshModal.titleAgent')
              : isPassphrase
                ? t('core.sshModal.titlePassphrase')
                : t('core.sshModal.titlePassword')
          }}
        </span>
      </div>
    </template>

    <form v-if="prompt" class="p-5 space-y-4 text-xs" @submit.prevent="submit">
      <div class="space-y-1">
        <p class="m-0 text-ink leading-relaxed">
          {{
            isAgent
              ? prompt.reason || t('core.sshModal.reasonAgent')
              : prompt.reason || (isPassphrase ? t('core.sshModal.reasonPassphrase') : t('core.sshModal.reasonPassword'))
          }}
        </p>
        <div class="font-mono-tabular text-[11px] text-ink-muted bg-surface border border-border rounded-md px-2.5 py-1.5">
          {{ prompt.username }}@{{ prompt.hostPort }}
        </div>
        <p v-if="isAgent" class="m-0 pt-1 text-[11px] leading-relaxed text-ink-muted">
          {{ t('core.sshModal.agentHintBefore') }}<code class="font-mono-tabular">ssh-add</code>{{ t('core.sshModal.agentHintAfter') }}
        </p>
      </div>

      <template v-if="!isAgent">
        <label class="flex flex-col gap-1.5">
          <span class="text-ink-secondary">{{ isPassphrase ? t('core.sshModal.labelPassphrase') : t('core.sshModal.labelPassword') }}</span>
          <input
            v-model="secretInput"
            type="password"
            data-testid="ssh-secret-input"
            data-modal-initial-focus
            class="input-field font-mono-tabular"
            :placeholder="isPassphrase ? t('core.sshModal.placeholderPassphrase') : t('core.sshModal.placeholderPassword')"
            required
          />
        </label>

        <label class="flex items-start gap-2 rounded-lg border border-border bg-surface px-3 py-2.5 cursor-pointer">
          <input
            v-model="saveSecret"
            type="checkbox"
            data-testid="ssh-secret-save-checkbox"
            class="mt-0.5 accent-accent"
          />
          <div class="space-y-0.5">
            <div class="font-medium text-ink">
              <template v-if="isFormSaveMode">
                {{ isPassphrase ? t('core.sshModal.saveFormPassphrase') : t('core.sshModal.saveFormPassword') }}
              </template>
              <template v-else>
                {{ isPassphrase ? t('core.sshModal.saveImmediatePassphrase') : t('core.sshModal.saveImmediatePassword') }}
              </template>
            </div>
            <div class="text-[11px] leading-relaxed text-ink-muted">
              <template v-if="isFormSaveMode">
                {{ t('core.sshModal.saveFormHint') }}
              </template>
              <template v-else>
                {{ t('core.sshModal.saveImmediateHint') }}
              </template>
            </div>
          </div>
        </label>
      </template>

      <div class="flex items-center justify-end gap-2 pt-1">
        <button type="button" data-testid="ssh-secret-cancel-btn" class="btn" @click="cancel">{{ t('core.common.cancel') }}</button>
        <button
          type="submit"
          data-testid="ssh-secret-submit-btn"
          :data-modal-initial-focus="isAgent ? '' : undefined"
          class="btn btn-primary"
          :disabled="!isAgent && !secretInput"
        >
          {{ isAgent ? t('core.sshModal.retryAgent') : t('core.sshModal.confirmContinue') }}
        </button>
      </div>
    </form>
  </BaseModal>
</template>
