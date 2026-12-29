import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import PlazaToolPricingTable from '../PlazaToolPricingTable.vue'
import type { PlazaToolPricing } from '@/api/modelPlaza'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) =>
        params ? `${key}:${JSON.stringify(params)}` : key
    })
  }
})

function tool(overrides: Partial<PlazaToolPricing> = {}): PlazaToolPricing {
  return {
    name: 'deepseek-tools-search',
    endpoint: '/v1/tools/search',
    method: 'POST',
    unit: 'per_1k_calls',
    price: 5,
    official_price: 5,
    official_discount_price: null,
    ...overrides
  }
}

function mountTable(
  tools: PlazaToolPricing[],
  rateMultiplier = 0.75,
  userRateMultiplier?: number | null
) {
  return mount(PlazaToolPricingTable, {
    props: { tools, rateMultiplier, userRateMultiplier: userRateMultiplier ?? null }
  })
}

describe('PlazaToolPricingTable', () => {
  it('renders endpoint, unit, paid price and official price', () => {
    const wrapper = mountTable([tool()])
    const text = wrapper.text()
    expect(text).toContain('/v1/tools/search')
    expect(text).toContain('modelPlaza.tools.units.per1kCalls')
    // 5 × 0.75
    expect(text).toContain('3.75')
    expect(text).toContain('5')
    expect(text).toContain('0.75x')
    wrapper.unmount()
  })

  it('uses user rate over group rate and keeps four decimals for page prices', () => {
    const wrapper = mountTable(
      [tool({ name: 'deepseek-tools-ocr', unit: 'per_1k_pages', price: 1.5 })],
      0.75,
      0.6
    )
    const text = wrapper.text()
    // 1.5 × 0.6 = 0.9
    expect(text).toContain('0.9')
    expect(text).toContain('0.6x')
    wrapper.unmount()
  })

  it('shows the limited-time official price badge for ASR/TTS', () => {
    const wrapper = mountTable(
      [
        tool({
          name: 'deepseek-tools-asr',
          unit: 'per_hour',
          price: 0.78,
          official_price: 0.78,
          official_discount_price: 0.39
        })
      ],
      1
    )
    const text = wrapper.text()
    expect(text).toContain('modelPlaza.tools.promoPrice')
    expect(text).toContain('0.39')
    wrapper.unmount()
  })
})
