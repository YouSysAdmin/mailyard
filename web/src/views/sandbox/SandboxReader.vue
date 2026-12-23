<script setup lang="ts">
// One captured message.
//
// A component and not a page, because the sandbox is a mail client -
// developers keep it open while a suite runs, and navigating away from
// the list to read one message and back again for the next is the thing
// that made it tiring.
//
// The SHELL is MessageReader, shared with the inbound log. What is this
// one's own is the envelope: a capture came from a credential we issued,
// so the question is not who sent it but what they sent it WITH, and
// how long it will be kept.
import { computed, ref, watch } from 'vue'
import { sandboxApi, type SandboxEmail } from '../../api/sandbox'
import { apiErrorMessage, browserURL } from '../../api/client'
import { useNotificationStore } from '../../stores/notification'
import { useProjectStore } from '../../stores/project'
import { formatDate } from '../../composables/formatDate'
import { useLatest } from '../../composables/useLatest'
import { humanSize } from '../../composables/humanSize'
import LoadingBlock from '../../components/LoadingBlock.vue'
import MessageReader from '../../components/MessageReader.vue'
import MessageViewer, { type ViewerAttachment } from '../../components/MessageViewer.vue'

const props = defineProps<{ id: string }>()
const emit = defineEmits<{ (e: 'deleted', id: string): void }>()

const notify = useNotificationStore()
const projStore = useProjectStore()

const loading = ref(true)
const email = ref<SandboxEmail | null>(null)
const raw = ref('')
const rawLoading = ref(false)

// What the message was sent WITH, as the person knows it: the name they
// gave the credential, or its username. A credential deleted since has
// no name left, and saying so beats showing an id nobody has seen.
const credentialName = computed(() => {
  const e = email.value
  if (!e) return ''

  if (e.credential_name || e.api_key_name) return e.credential_name || e.api_key_name
  if (e.credential_id || e.api_key_id) return 'Deleted credential'

  return '-'
})

// The download URLs only this caller can build - see ViewerAttachment.
const viewerAttachments = computed<ViewerAttachment[]>(() => {
  const e = email.value
  if (!e) return []

  return (e.attachments ?? []).map((a, i) => ({ ...a, url: sandboxApi.attachmentUrl(e.id, i) }))
})

const begin = useLatest()
const beginRaw = useLatest()

async function load() {
  const wanted = begin()
  // Whatever raw source is still on its way is the previous message's.
  beginRaw()
  loading.value = true
  raw.value = ''
  rawLoading.value = false
  try {
    const res = await sandboxApi.get(props.id)
    if (wanted()) email.value = res.data.sandbox_email
  } catch (e) {
    if (!wanted()) return

    email.value = null
    notify.error(apiErrorMessage(e, 'Failed to load the message'))
  } finally {
    if (wanted()) loading.value = false
  }
}

// The viewer owns which tab is open and says so - raw is the one tab
// whose content is fetched separately, and only when somebody looks.
async function onTab(tab: string) {
  if (tab === 'raw') await loadRaw()
}

async function loadRaw() {
  if (raw.value || rawLoading.value) return

  const wanted = beginRaw()
  rawLoading.value = true
  try {
    const res = await sandboxApi.raw(props.id)
    if (!wanted()) return

    raw.value = typeof res.data === 'string' ? res.data : String(res.data)
  } catch (e) {
    if (wanted()) notify.error(apiErrorMessage(e, 'Failed to load the raw message'))
  } finally {
    if (wanted()) rawLoading.value = false
  }
}

async function copyRaw() {
  await loadRaw()
  // Not read, or read for a message no longer open.
  if (!raw.value) return

  try {
    await navigator.clipboard.writeText(raw.value)
    notify.success('Raw message copied')
  } catch {
    notify.error('Could not copy to the clipboard')
  }
}

async function remove() {
  const id = props.id
  try {
    await sandboxApi.remove(id)
    // The list owns the selection, so it decides what to show next.
    emit('deleted', id)
  } catch (e) {
    notify.error(apiErrorMessage(e, 'Failed to delete the message'))
  }
}

// Reloads when the selection changes, which in this layout is a click in
// the list rather than a navigation.
watch(() => props.id, load, { immediate: true })
</script>

<template>
  <LoadingBlock v-if="loading" />

  <MessageReader
    v-else-if="email"
    :subject="email.subject"
    :sender="email.sender"
    :recipients="email.recipients"
    :message-id="email.id"
  >
    <template #actions>
      <a class="btn btn-secondary btn-sm" :href="browserURL(`/sandbox/${email.id}/eml`)">
        Download .eml
      </a>
      <button v-if="projStore.can('sandbox:delete')" class="btn btn-danger btn-sm" @click="remove">
        Delete
      </button>
    </template>

    <template #envelope>
      <div>
        <dt>Submitted via</dt>
        <dd>{{ email.source === 'api' ? 'HTTP API' : 'SMTP submission' }}</dd>
      </div>
      <div>
        <dt>Credential</dt>
        <dd>{{ credentialName }}</dd>
      </div>
      <div>
        <dt>Client address</dt>
        <dd>
          <code>{{ email.client_ip || '-' }}</code>
        </dd>
      </div>
      <div>
        <dt>Size</dt>
        <dd>{{ humanSize(email.size) }}</dd>
      </div>
      <div>
        <dt>Captured</dt>
        <dd>{{ formatDate(email.received_at) }}</dd>
      </div>
      <div>
        <dt>Expires</dt>
        <dd>{{ email.expires_at ? formatDate(email.expires_at) : 'kept until the cap' }}</dd>
      </div>
      <div class="details-note">
        The envelope is what a receiving server would have routed on. It differs from the From and
        To headers whenever a Bcc or a separate return path is in play, which is usually the thing
        worth checking here.
      </div>
    </template>

    <MessageViewer
      :key="email.id"
      class="viewer"
      :html="email.html_body"
      :text="email.text_body"
      :title="email.subject || 'Captured message'"
      :headers="email.headers"
      :attachments="viewerAttachments"
      raw
      fill
      @tab="onTab"
    >
      <template #raw>
        <div class="raw-actions">
          <button class="btn btn-secondary btn-sm" @click="copyRaw">Copy</button>
          <a
            class="btn btn-secondary btn-sm"
            :href="browserURL(`/sandbox/${email.id}/raw`)"
            target="_blank"
            rel="noopener"
          >
            Open
          </a>
        </div>
        <LoadingBlock v-if="rawLoading" />
        <pre v-else class="reader-pre">{{ raw }}</pre>
      </template>
    </MessageViewer>
  </MessageReader>
</template>

<style scoped>
.viewer {
  flex: 1 1 0;
}

.reader-pre {
  margin: 0;
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.6;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}

.raw-actions {
  display: flex;
  gap: 8px;
  margin-bottom: 12px;
}
</style>
