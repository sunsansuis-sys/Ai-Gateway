import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import AdminExternalRefundsView from '../AdminExternalRefundsView.vue'

const api = vi.hoisted(() => ({ getExternalRefunds: vi.fn(), getExternalRefund: vi.fn(), reviewExternalRefund: vi.fn() }))
vi.mock('@/api/admin/payment', () => ({ adminPaymentAPI: api, default: api }))
vi.mock('vue-i18n', async (importOriginal) => ({ ...await importOriginal<typeof import('vue-i18n')>(), useI18n: () => ({ t: (key: string) => key }) }))
const event = { id: 1, order_id: 2, refund_no: 'refund-1', trade_no: 'trade-1', provider_key: 'alipay', instance_id: '3', amount: 10, status: 'review', reason: 'conflict', created_at: '' }
const data = () => ({ event: { ...event }, order: { id: 2, out_trade_no: 'order-2', pay_amount: 100, refund_amount: 0, currency: 'CNY', status: 'COMPLETED' }, attempts: [], rebates: [], audit_logs: [] })
function setup() {
  return mount(AdminExternalRefundsView, { global: { plugins: [createPinia()], stubs: {
    AppLayout: { template: '<div><slot /></div>' },
    BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' }, Pagination: true
  } } })
}
async function open(wrapper: ReturnType<typeof setup>) {
  await flushPromises()
  await wrapper.findAll('button').find(x => x.text() === 'common.view')!.trigger('click')
  await flushPromises()
}
describe('External refund manual review', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getExternalRefunds.mockResolvedValue({ data: { items: [{ ...event }], total: 1 } })
    api.getExternalRefund.mockResolvedValue({ data: data() })
    api.reviewExternalRefund.mockResolvedValue({ data: { ...event, status: 'applied' } })
  })
  it('defaults to pending review and requires both a reason and confirmation', async () => {
    const wrapper = setup(); await open(wrapper)
    expect(api.getExternalRefunds).toHaveBeenCalledWith(expect.objectContaining({ status: 'review', page: 1 }))
    const recheck = wrapper.findAll('button').find(x => x.text() === 'externalRefund.recheck')!
    expect(recheck.attributes('disabled')).toBeDefined()
    await wrapper.find('textarea').setValue('merchant reference checked')
    expect(recheck.attributes('disabled')).toBeDefined()
    await wrapper.find('input[type="checkbox"]').setValue(true)
    await recheck.trigger('click'); await flushPromises()
    expect(api.reviewExternalRefund).toHaveBeenCalledWith(1, 'recheck', 'merchant reference checked')
  })
  it('offers only notes for notifications without an exact refund identity', async () => {
    const detail = data(); detail.event.refund_no = 'notice:123'
    api.getExternalRefund.mockResolvedValue({ data: detail })
    const wrapper = setup(); await open(wrapper)
    expect(wrapper.findAll('button').some(x => x.text() === 'externalRefund.recheck')).toBe(false)
    await wrapper.find('textarea').setValue('awaiting merchant evidence')
    await wrapper.findAll('button').find(x => x.text() === 'externalRefund.saveNote')!.trigger('click')
    await flushPromises()
    expect(api.reviewExternalRefund).toHaveBeenCalledWith(1, 'note', 'awaiting merchant evidence')
  })
  it('blocks duplicate submissions while a request is pending', async () => {
    let resolve!: (value: unknown) => void
    api.reviewExternalRefund.mockReturnValue(new Promise(r => { resolve = r }))
    const wrapper = setup(); await open(wrapper)
    await wrapper.find('textarea').setValue('checked')
    const button = wrapper.findAll('button').find(x => x.text() === 'externalRefund.saveNote')!
    await button.trigger('click'); await button.trigger('click')
    expect(api.reviewExternalRefund).toHaveBeenCalledTimes(1)
    resolve({ data: event }); await flushPromises()
  })
  it('keeps entered evidence when the request fails', async () => {
    api.reviewExternalRefund.mockRejectedValue(new Error('offline'))
    const wrapper = setup(); await open(wrapper)
    await wrapper.find('textarea').setValue('keep this evidence')
    await wrapper.findAll('button').find(x => x.text() === 'externalRefund.saveNote')!.trigger('click')
    await flushPromises()
    expect(wrapper.find('textarea').element.value).toBe('keep this evidence')
    expect(wrapper.find('[role="alert"]').exists()).toBe(true)
  })
})
