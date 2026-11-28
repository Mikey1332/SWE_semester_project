"use client";

import { useEffect, useRef } from "react";
import type { UnfinishedOrder } from "./order-retry";

export function OrderConfirmation({
  order,
  title,
  outcome,
  onCancel,
  onConfirm,
}: {
  order: UnfinishedOrder;
  title: string;
  outcome: string;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const confirmed = useRef(false);
  const action = order.action === "buy" ? "Buy" : "Sell";

  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);

  return (
    <dialog
      ref={dialog}
      aria-labelledby="order-confirmation-title"
      aria-describedby="order-confirmation-timing"
      className="fixed inset-0 m-auto max-h-[calc(100dvh-32px)] w-[calc(100%-32px)] max-w-[440px] overflow-y-auto rounded-[14px] border border-line bg-bg p-7 text-ink shadow-[0_25px_100px_#0002] backdrop:bg-black/30"
      onCancel={onCancel}
      onClick={(event) => {
        if (event.target === event.currentTarget) onCancel();
      }}
    >
      <h2 id="order-confirmation-title" className="text-[23px] font-semibold">
        Confirm {order.action} order
      </h2>
      <p className="mt-3 text-[14px] leading-relaxed">
        {action} <strong>{order.quantity.toLocaleString()} {outcome}</strong>{" "}
        contracts for <strong>{title}</strong> at{" "}
        <strong>{order.price} Music Notes</strong> per contract.
      </p>
      <p className="mt-3 text-[13px] font-semibold">
        {order.action === "buy" ? "Maximum cost" : "Minimum proceeds"}: {" "}
        {(order.price * order.quantity).toLocaleString()} Music Notes
      </p>
      <p id="order-confirmation-timing" className="mt-4 text-[13px] leading-relaxed text-muted">
        {order.price >= 40 && order.price <= 60
          ? "Your order will usually start filling after around one minute. The bot fills up to five contracts per order every five seconds."
          : "The bot only fills orders priced from 40 to 60 Music Notes. At this price, your order will wait for another trader to match it."}{" "}
        You can cancel any unfilled amount from Pending Orders while you wait.
        Another trader may match it sooner; timing is not guaranteed.
      </p>
      <div className="mt-6 flex justify-end gap-3">
        <button
          type="button"
          autoFocus
          className="rounded-[7px] border border-line px-4 py-3 text-[13px] font-semibold"
          onClick={onCancel}
        >
          Go back
        </button>
        <button
          type="button"
          className="rounded-[7px] bg-ink-strong px-4 py-3 text-[13px] font-semibold text-white hover:bg-[#414b40]"
          onClick={() => {
            if (confirmed.current) return;
            confirmed.current = true;
            onConfirm();
          }}
        >
          Confirm {order.action}
        </button>
      </div>
    </dialog>
  );
}
