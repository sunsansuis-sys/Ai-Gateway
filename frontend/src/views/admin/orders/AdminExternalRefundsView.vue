<template>
  <AppLayout>
    <div class="space-y-4">
      <h1 class="text-xl font-semibold">{{ t('externalRefund.title') }}</h1>
      <p class="text-sm text-gray-500">{{ t('externalRefund.help') }}</p>
      <form class="card flex flex-wrap gap-3 p-4" @submit.prevent="page = 1; load()">
        <select v-model="status" class="input w-40" :aria-label="t('externalRefund.status')">
          <option value="review">{{ t('externalRefund.review') }}</option>
          <option value="applied">{{ t('externalRefund.applied') }}</option>
          <option value="linked">{{ t('externalRefund.linked') }}</option>
          <option value="">{{ t('externalRefund.all') }}</option>
        </select>
        <input v-model="orderID" type="number" min="1" step="1" class="input w-48" :placeholder="t('externalRefund.order')" :aria-label="t('externalRefund.order')" />
        <button class="btn btn-primary" :disabled="loading">{{ t('externalRefund.search') }}</button>
      </form>
      <p v-if="error" role="alert" class="text-red-600">{{ error }}</p>
      <div class="card overflow-x-auto">
        <p v-if="loading" class="p-4">{{ t('common.loading') }}</p>
        <table v-else class="w-full text-left text-sm">
          <thead><tr><th class="p-3">ID / {{ t('externalRefund.order') }}</th><th>{{ t('externalRefund.refund') }}</th><th>{{ t('externalRefund.amount') }}</th><th>{{ t('externalRefund.status') }}</th><th>{{ t('externalRefund.reason') }}</th><th>{{ t('common.actions') }}</th></tr></thead>
          <tbody><tr v-for="row in rows" :key="row.id" class="border-t dark:border-dark-600">
            <td class="p-3">{{ row.id }} / #{{ row.order_id }}</td>
            <td class="max-w-60 break-all">{{ row.refund_no }}<div class="text-xs text-gray-500">{{ row.provider_key }} / {{ row.instance_id }}</div></td>
            <td>{{ row.amount.toFixed(2) }}</td><td>{{ t('externalRefund.' + row.status) }}</td>
            <td class="max-w-72 break-words">{{ row.reason || '—' }}</td>
            <td><button class="btn btn-secondary m-2" :disabled="detailLoading || busy" @click="open(row.id)">{{ t('common.view') }}</button></td>
          </tr></tbody>
        </table>
        <p v-if="!loading && !rows.length" class="p-6 text-center text-gray-500">{{ t('externalRefund.empty') }}</p>
      </div>
      <Pagination v-if="total" :page="page" :page-size="20" :total="total" @update:page="changePage" />
    </div>
    <BaseDialog :show="!!detail" :title="t('externalRefund.title')" width="wide" @close="close">
      <div v-if="detail" class="space-y-4">
        <dl class="grid grid-cols-1 gap-2 break-all sm:grid-cols-2 text-sm">
          <div>{{ t('externalRefund.order') }}: #{{ detail.order.id }} / {{ detail.order.out_trade_no }}</div>
          <div>{{ t('externalRefund.status') }}: {{ t('externalRefund.' + detail.event.status) }} / {{ detail.order.status }}</div>
          <div>{{ t('externalRefund.refund') }}: {{ detail.event.refund_no }}</div>
          <div>{{ t('externalRefund.trade') }}: {{ detail.event.trade_no }}</div>
          <div>{{ t('externalRefund.amount') }}: {{ detail.event.amount.toFixed(2) }} {{ detail.order.currency || '—' }}</div>
          <div>{{ t('externalRefund.paid') }}: {{ detail.order.pay_amount.toFixed(2) }} {{ detail.order.currency || '—' }}</div>
          <div>{{ t('externalRefund.total') }}: {{ (detail.order.refund_amount || 0).toFixed(2) }} USD</div>
          <div>{{ t('externalRefund.reason') }}: {{ detail.event.reason || '—' }}</div>
        </dl>
        <h2 class="font-semibold">{{ t('externalRefund.attempts') }}</h2>
        <p v-if="!detail.attempts.length" class="text-sm text-gray-500">{{ t('externalRefund.none') }}</p>
        <ul class="text-sm"><li v-for="item in detail.attempts" :key="item.id" class="break-all">#{{ item.id }} · {{ item.refund_no }} · {{ item.status }} · {{ item.amount }} USD / {{ item.gateway_amount }} {{ detail.order.currency }}</li></ul>
        <h2 class="font-semibold">{{ t('externalRefund.rebates') }}</h2>
        <p v-if="!detail.rebates.length" class="text-sm text-gray-500">{{ t('externalRefund.none') }}</p>
        <ul class="text-sm"><li v-for="item in detail.rebates" :key="item.id">#{{ item.id }} · {{ t('externalRefund.user') }} #{{ item.user_id }} · {{ item.amount }} USD · {{ t('externalRefund.clawed') }} {{ item.clawed_amount }} USD</li></ul>
        <h2 class="font-semibold">{{ t('externalRefund.audit') }}</h2>
        <div class="max-h-52 overflow-y-auto space-y-2 text-xs"><p v-for="log in detail.audit_logs" :key="log.id" class="break-words">{{ log.created_at }} · {{ log.operator }} · {{ log.action }}<br />{{ log.detail }}</p></div>
        <p class="text-sm text-amber-700 dark:text-amber-400">{{ t('externalRefund.recheckHelp') }}</p>
        <textarea v-model="note" maxlength="1000" rows="3" class="input w-full" :disabled="busy" :placeholder="t('externalRefund.note')" :aria-label="t('externalRefund.note')" />
        <label v-if="canRecheck" class="flex gap-2 text-sm"><input v-model="confirmed" type="checkbox" :disabled="busy" />{{ t('externalRefund.confirm') }}</label>
        <p v-if="actionError" role="alert" class="text-red-600 text-sm">{{ actionError }}</p>
        <div class="flex gap-3">
          <button class="btn btn-secondary" :disabled="busy || !note.trim()" @click="submit('note')">{{ t('externalRefund.saveNote') }}</button>
          <button v-if="canRecheck" class="btn btn-primary" :disabled="busy || !note.trim() || !confirmed" @click="submit('recheck')">{{ busy ? t('common.submitting') : t('externalRefund.recheck') }}</button>
        </div>
      </div>
    </BaseDialog>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminPaymentAPI, type ExternalRefundDetail, type ExternalRefundEvent } from '@/api/admin/payment'
import { useAppStore } from '@/stores/app'
import { extractI18nErrorMessage } from '@/utils/apiError'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Pagination from '@/components/common/Pagination.vue'

const { t } = useI18n()
const app = useAppStore()
const rows = ref<ExternalRefundEvent[]>([])
const detail = ref<ExternalRefundDetail | null>(null)
const page = ref(1), total = ref(0), status = ref('review'), orderID = ref('')
const loading = ref(false), detailLoading = ref(false), busy = ref(false), confirmed = ref(false)
const note = ref(''), error = ref(''), actionError = ref('')
let generation = 0
const canRecheck = computed(() => detail.value?.event.status === 'review' && !detail.value.event.refund_no.startsWith('notice:') && detail.value.event.amount > 0)
const message = (err: unknown) => extractI18nErrorMessage(err, t, 'payment.errors', t('common.error'))
async function load() {
  const current = ++generation
  loading.value = true; error.value = ''
  try {
    const response = await adminPaymentAPI.getExternalRefunds({ page: page.value, page_size: 20, status: status.value, order_id: orderID.value ? Number(orderID.value) : undefined })
    if (current === generation) { rows.value = response.data.items; total.value = response.data.total }
  } catch (err) { if (current === generation) { error.value = message(err); rows.value = []; total.value = 0 } }
  finally { if (current === generation) loading.value = false }
}
async function open(id: number) {
  detailLoading.value = true; error.value = ''
  try { detail.value = (await adminPaymentAPI.getExternalRefund(id)).data; note.value = ''; confirmed.value = false; actionError.value = '' }
  catch (err) { error.value = message(err) }
  finally { detailLoading.value = false }
}
function close() { if (!busy.value) detail.value = null }
function changePage(value: number) { page.value = value; load() }
async function submit(action: 'note' | 'recheck') {
  if (!detail.value || busy.value || !note.value.trim() || (action === 'recheck' && (!confirmed.value || !canRecheck.value))) return
  busy.value = true; actionError.value = ''
  const id = detail.value.event.id
  try {
    const result = await adminPaymentAPI.reviewExternalRefund(id, action, note.value.trim())
    detail.value = (await adminPaymentAPI.getExternalRefund(id)).data
    note.value = ''; confirmed.value = false
    app.showSuccess(t(action === 'recheck' && result.data.status === 'review' ? 'externalRefund.stillReview' : 'common.saved'))
    await load()
  } catch (err) { actionError.value = message(err) }
  finally { busy.value = false }
}
onMounted(load)
</script>
