<template>
  <div class="border-t border-gray-100 px-5 py-4 dark:border-dark-700/60">
    <div class="mb-2 flex flex-wrap items-baseline justify-between gap-2">
      <h4 class="text-sm font-semibold text-gray-900 dark:text-white">
        {{ t('modelPlaza.tools.title') }}
      </h4>
      <span class="text-xs text-gray-400 dark:text-dark-500">
        {{ t('modelPlaza.tools.subtitle') }}
      </span>
    </div>
    <div class="overflow-x-auto">
      <table class="w-full min-w-[640px] table-auto border-collapse text-sm tabular-nums">
        <thead>
          <tr
            class="text-xs font-semibold uppercase tracking-wider text-gray-500 dark:text-dark-400"
          >
            <th class="py-2 pr-4 text-left">{{ t('modelPlaza.tools.endpoint') }}</th>
            <th class="px-3 py-2 text-left">{{ t('modelPlaza.tools.unit') }}</th>
            <th class="px-3 py-2 text-left">{{ t('modelPlaza.table.paidPrice') }}</th>
            <th
              class="border-l border-gray-100 px-3 py-2 text-left dark:border-dark-700/60"
            >
              {{ t('modelPlaza.table.officialPrice') }}
            </th>
            <th
              class="border-l border-gray-100 py-2 pl-3 pr-5 text-right dark:border-dark-700/60"
            >
              {{ t('modelPlaza.table.rate') }}
            </th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="tool in tools"
            :key="tool.name"
            class="border-t border-gray-100 dark:border-dark-800"
          >
            <td class="py-2.5 pr-4 align-middle">
              <div class="flex flex-wrap items-center gap-2">
                <span
                  class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-[10px] font-medium text-gray-500 dark:bg-dark-700/70 dark:text-dark-300"
                >
                  {{ tool.method }}
                </span>
                <span class="break-all font-mono text-xs text-gray-900 dark:text-white">
                  {{ tool.endpoint }}
                </span>
              </div>
            </td>
            <td class="px-3 py-2.5 align-middle text-xs text-gray-500 dark:text-dark-400">
              {{ unitLabel(tool.unit) }}
            </td>
            <td
              class="px-3 py-2.5 align-middle font-mono font-semibold text-gray-900 dark:text-gray-50"
            >
              {{ paid(tool) }}
            </td>
            <td
              class="border-l border-gray-100 px-3 py-2.5 align-middle font-mono text-xs text-gray-500 dark:border-dark-700/60 dark:text-dark-400"
            >
              {{ formatPrice(tool.official_price) }}
              <span
                v-if="tool.official_discount_price != null"
                class="ml-1 rounded bg-amber-50 px-1 py-0.5 font-sans text-[10px] text-amber-700 dark:bg-amber-900/20 dark:text-amber-300"
              >
                {{ t('modelPlaza.tools.promoPrice', { price: formatPrice(tool.official_discount_price) }) }}
              </span>
            </td>
            <td
              class="border-l border-gray-100 py-2.5 pl-3 pr-5 text-right align-middle font-mono text-xs dark:border-dark-700/60"
            >
              <span class="font-bold text-gray-700 dark:text-gray-300">{{ effectiveRate }}x</span>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <p class="mt-2 text-xs text-gray-400 dark:text-dark-500">{{ t('modelPlaza.tools.note') }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { PlazaToolPricing, PlazaToolUnit } from '@/api/modelPlaza'

const props = defineProps<{
  tools: PlazaToolPricing[]
  /** 分组默认倍率。 */
  rateMultiplier: number
  /** 用户专属倍率；与默认不同时实付按此计算。 */
  userRateMultiplier?: number | null
}>()

const { t } = useI18n()

const effectiveRate = computed(() => props.userRateMultiplier ?? props.rateMultiplier)

function unitLabel(unit: PlazaToolUnit): string {
  switch (unit) {
    case 'per_1k_calls':
      return t('modelPlaza.tools.units.per1kCalls')
    case 'per_1k_pages':
      return t('modelPlaza.tools.units.per1kPages')
    case 'per_hour':
      return t('modelPlaza.tools.units.perHour')
    case 'per_10k_chars':
      return t('modelPlaza.tools.units.per10kChars')
    default:
      return unit
  }
}

/** 价格保底 2 位小数；小于 1 时保留更多有效位，避免出现 0.00。 */
function formatPrice(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(value)) return '-'
  const abs = Math.abs(value)
  const decimals = abs >= 1 ? 2 : abs >= 0.01 ? 4 : 6
  let text = value.toFixed(decimals)
  if (text.includes('.')) {
    text = text.replace(/0+$/, '').replace(/\.$/, '')
  }
  return text
}

function paid(tool: PlazaToolPricing): string {
  if (tool.price == null) return '-'
  return formatPrice(tool.price * effectiveRate.value)
}
</script>
