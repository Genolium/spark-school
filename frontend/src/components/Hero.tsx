"use client";

import React, { useState, useEffect } from "react";
import { BlurImage } from "./BlurImage";
import { motion } from "framer-motion";
import { ArrowUpRight, CheckCircle2, Video, FileText } from "lucide-react";
import { api, PlacesStats, CoursePricing } from "@/lib/api";
import { trackFunnelStep } from "@/lib/analytics";
import { getExperiment } from "@/lib/experiments";
import { DEFAULT_PRICING, isPricingSalesClosed } from "@/lib/pricing-defaults";
import { grossUpNpdTax } from "@/lib/npd-tax";

interface HeroProps {
  onOpenPayment?: () => void;
  onOpenLeadMagnet?: () => void;
  onOpenChances?: () => void;
}

export function Hero({ onOpenChances }: HeroProps) {
  const [places, setPlaces] = useState<PlacesStats | null>(null);
  const [pricing, setPricing] = useState<CoursePricing>(DEFAULT_PRICING);

  useEffect(() => {
    api.getPlacesStats().then(setPlaces).catch(() => {});
    api.getCoursePricing().then(setPricing).catch(() => {});
  }, []);

  const formatRub = (num: number) => {
    return (num || 0).toString().replace(/\B(?=(\d{3})+(?!\d))/g, " ");
  };

  const salesClosed = isPricingSalesClosed(pricing);

  // Dynamically determine the lowest price among available active tiers
  const validPrices = salesClosed
    ? []
    : [
        pricing.basic_enabled !== false ? pricing.basic_price : null,
        pricing.basic_feedback_enabled !== false ? pricing.basic_feedback_price : null,
        pricing.accelerator_enabled !== false ? pricing.accelerator_price : null,
        pricing.vip_enabled !== false ? pricing.vip_price : null,
      ].filter((p): p is number => typeof p === "number" && p > 0);
  const minNetPrice = validPrices.length > 0 ? Math.min(...validPrices) : 3333;
  const minPrice = grossUpNpdTax(minNetPrice);

  // A/B winner (p = 0.049, 7 payments vs 1 for the control): the "path to
  // the grant" headline is now permanent.
  const headline = (
    <>
      ПРОЙДИ ПУТЬ
      <br />
      ДО ГРАНТА $20,000
      <br />
      С ЛИЧНЫМ МЕНТОРОМ
    </>
  );

  const ctaVariant = getExperiment("hero_cta_copy");
  const ctaLabel =
    validPrices.length === 0
      ? "Продажи закрыты до 2-го этапа"
      : ctaVariant === "benefit"
        ? `Начать подготовку от ${formatRub(minPrice)} ₽`
        : ctaVariant === "diagnostic"
          ? "Пройти диагностику и выбрать тариф"
          : `Выбрать тариф от ${formatRub(minPrice)} ₽`;

  return (
    <section id="hero-canvas" className="relative w-full max-w-[1520px] mx-auto px-3 sm:px-6 pt-24 sm:pt-28 pb-8">
      {/* ========================================================================= */}
      {/* MASTER EXPANSIVE SPATIAL BENTO CANVAS                                      */}
      {/* ========================================================================= */}
      <div className="relative w-full min-h-[82vh] lg:min-h-[86vh] rounded-3xl sm:rounded-[32px] overflow-hidden border border-emerald-500/25 dark:border-white/20 shadow-[0_20px_50px_rgba(16,185,129,0.12)] dark:shadow-[0_30px_100px_rgba(0,0,0,0.5)] flex flex-col justify-between p-6 sm:p-12 lg:p-14 bg-[#121316]">
        
        {/* Responsive Background Photograph */}
        <div className="absolute inset-0 z-0">
          {/* Desktop & Tablet: Campus Architectural Photograph */}
          <div className="hidden sm:block absolute inset-0">
            <BlurImage
              src="/spatial-campus-hero.webp"
              alt="Кампус University of Wyoming и Скалистые горы — место академической стажировки так называемого Иля"
              fill
              priority
              quality={75}
              className="object-cover object-center"
              sizes="100vw"
            />
          </div>

          {/* Mobile: same Wyoming campus crop as desktop */}
          <div className="block sm:hidden absolute inset-0">
            <BlurImage
              src="/spatial-campus-hero.webp"
              alt="Кампус University of Wyoming и Скалистые горы — место академической стажировки так называемого Иля"
              fill
              priority
              quality={75}
              className="object-cover object-[center_30%]"
              sizes="100vw"
            />
          </div>

          {/* Natural Vignette for Contrast (Reduced by 50% for brighter, vibrant background) */}
          <div className="absolute inset-0 bg-gradient-to-b from-black/25 via-transparent to-black/45" />
          <div className="absolute inset-0 bg-gradient-to-r from-black/35 via-transparent to-black/40" />
        </div>


        {/* ========================================================================= */}
        {/* TOP STATUS BAR: Micro-Tag Pills with Muted Accent Tints                   */}
        {/* ========================================================================= */}
        <div className="relative z-20 flex flex-wrap items-center justify-between gap-4">
          <motion.div
            initial={{ opacity: 0, y: -10 }}
            animate={{ opacity: 1, y: 0 }}
            className="inline-flex items-center gap-2.5 px-4 py-2 rounded-full bg-black/50 hover:bg-black/60 backdrop-blur-xl border border-white/25 text-xs font-mono text-white shadow-lg transition-all"
          >
            <span className={`w-2 h-2 rounded-full ${salesClosed ? "bg-rose-400" : "bg-emerald-400 animate-pulse"}`} />
            <span className="font-semibold text-white">{salesClosed ? "Продажи закрыты до 2-го этапа" : "Набор открыт"}</span>
            <span className="text-white/40">•</span>
            <span className="text-slate-200">Поток SPARK 2027</span>
          </motion.div>
        </div>

        {/* ========================================================================= */}
        {/* MAIN EDITORIAL HERO CONTENT                                               */}
        {/* ========================================================================= */}
        <div className="relative z-20 grid grid-cols-1 lg:grid-cols-12 gap-10 items-end mt-4 sm:mt-12 mb-4">
          
          {/* LEFT: Massive Clean Headline & High-Contrast CTAs */}
          <div className="lg:col-span-8 flex flex-col justify-end">
            <motion.div
              initial={{ opacity: 0, y: 20 }}
              animate={{ opacity: 1, y: 0 }}
              transition={{ duration: 0.6 }}
            >
              <h1 className="font-heading text-4xl sm:text-6xl lg:text-[76px] font-extrabold tracking-tight leading-[1.04] text-white">
                {headline}
              </h1>

              {/* Subtitle */}
              <p className="mt-6 text-base sm:text-lg text-white max-w-2xl leading-relaxed font-medium drop-shadow-[0_2px_10px_rgba(0,0,0,0.7)]">
                Практический проект от финалиста программы SPARK 2026. Разборы победных заявок, шаблоны документов, симуляция 20-минутного интервью на персональном созвоне с обратной связью и закрытые инсайды отбора.
              </p>

              {/* High-Contrast Action Buttons */}
              <div className="mt-8 flex flex-col sm:flex-row items-stretch sm:items-center gap-4">
                <a
                  href="/#pricing"
                  onClick={() => trackFunnelStep("pricing_select_tier", { source: "hero_cta" })}
                  className="btn-primary-mono px-8 py-4 text-sm sm:text-base flex items-center justify-center gap-2.5 active:scale-95 group shadow-2xl font-bold"
                >
                  <span>{ctaLabel}</span>
                  <ArrowUpRight className="w-4 h-4 transition-transform group-hover:translate-x-0.5 group-hover:-translate-y-0.5 stroke-[2.5]" />
                </a>

                <button
                  type="button"
                  onClick={() => {
                    trackFunnelStep("diagnostic_start", { source: "hero_cta" });
                    onOpenChances?.();
                  }}
                  className="px-7 py-4 rounded-full text-xs sm:text-sm flex items-center justify-center gap-2.5 active:scale-95 transition-all font-semibold bg-white/20 hover:bg-white/30 text-white border border-white/35 backdrop-blur-xl shadow-xl group cursor-pointer"
                >
                  <span>Пройти диагностику</span>
                </button>
              </div>

              {/* Trust Indicators with live database spots count */}
              <div className="mt-6 flex flex-wrap items-center gap-5 text-xs font-mono text-white/90 drop-shadow-[0_1px_4px_rgba(0,0,0,0.8)]">
                <span className="flex items-center gap-1.5 text-emerald-400 font-semibold">
                  <CheckCircle2 className="w-4 h-4 text-emerald-400" />
                  100% практический опыт
                </span>
                <span className="text-white/40">•</span>
                <span className="text-white/90">
                  {places
                    ? `Лимит: ${places.total_capacity} мест • Осталось ${places.spots_left}`
                    : "Набор в поток SPARK 2027 открыт"}
                </span>
              </div>
            </motion.div>
          </div>

          {/* RIGHT: Floating Spatial Bento Micro-Widgets */}
          <div className="lg:col-span-4 flex flex-col gap-4 items-stretch lg:items-end">
            
            {/* Floating Widget 1: Mock-Interview Live Simulation */}
            <motion.div
              initial={{ opacity: 0, x: 20 }}
              animate={{ opacity: 1, x: 0 }}
              transition={{ duration: 0.6, delay: 0.2 }}
              className="w-full max-w-sm p-5 sm:p-6 rounded-2xl bg-white/95 backdrop-blur-3xl border border-emerald-500/25 shadow-[0_20px_50px_rgba(0,0,0,0.25)] transition-all group"
            >
              <div className="flex items-center gap-2.5 mb-3.5">
                <div className="w-8 h-8 rounded-full bg-emerald-500/15 flex items-center justify-center text-emerald-800">
                  <Video className="w-4 h-4" />
                </div>
                <div>
                  <span className="text-xs font-mono font-bold uppercase text-slate-900 tracking-wide block">
                    Live Mock-Interview
                  </span>
                  <span className="text-xs text-slate-600 font-semibold">
                    Созвон 45–60 мин • Разбор 1-на-1
                  </span>
                </div>
              </div>

              <p className="text-xs sm:text-[13px] text-slate-700 leading-relaxed font-normal mb-4">
                Репетиция настоящего 20-минутного интервью на английском с разбором стресс-вопросов и детальной обратной связью на созвоне 45–60 мин.
              </p>

              <div className="pt-3.5 border-t border-emerald-500/15 flex items-center justify-end text-xs font-mono">
                <span className="text-slate-900 font-bold text-xs sm:text-[13px]">Созвон 45–60 мин • 1-на-1</span>
              </div>
            </motion.div>

            {/* Floating Widget 2: Documents Checklist Card */}
            <motion.div
              initial={{ opacity: 0, x: 20 }}
              animate={{ opacity: 1, x: 0 }}
              transition={{ duration: 0.6, delay: 0.3 }}
              className="w-full max-w-sm p-5 sm:p-6 rounded-2xl bg-white/95 backdrop-blur-3xl border border-emerald-500/25 shadow-[0_20px_50px_rgba(0,0,0,0.25)] transition-all group"
            >
              <div className="flex items-center gap-2.5 mb-3.5">
                <div className="w-8 h-8 rounded-full bg-emerald-500/15 flex items-center justify-center text-emerald-800">
                  <FileText className="w-4 h-4" />
                </div>
                <div>
                  <span className="text-xs font-mono font-bold uppercase text-slate-900 tracking-wide block">
                    Пакет документов
                  </span>
                  <span className="text-xs text-slate-600 font-semibold">
                    1-й тур программы
                  </span>
                </div>
              </div>

              <div className="space-y-2 text-xs sm:text-[13px] mb-4">
                <div className="flex items-center gap-2.5">
                  <span className="text-emerald-500 font-bold text-sm">✓</span>
                  <span className="text-slate-900 font-semibold">Резюме</span>
                </div>
                <div className="flex items-center gap-2.5">
                  <span className="text-emerald-500 font-bold text-sm">✓</span>
                  <span className="text-slate-900 font-semibold">Эссе</span>
                </div>
                <div className="flex items-center gap-2.5">
                  <span className="text-emerald-500 font-bold text-sm">✓</span>
                  <span className="text-slate-900 font-semibold">Видеовизитка</span>
                </div>
              </div>

              <div className="pt-3.5 border-t border-emerald-500/15 hidden sm:flex items-center justify-between text-xs font-mono">
                <span className="text-emerald-700 font-semibold flex items-center gap-1.5 text-xs sm:text-[13px]">
                  <span className="w-2 h-2 rounded-full bg-emerald-500" />
                  Готовность к подаче
                </span>
                <span className="text-slate-900 font-bold text-xs sm:text-[13px]">100% соответствие</span>
              </div>
            </motion.div>

          </div>

        </div>

      </div>
    </section>
  );
}
